package egress

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	domain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
)

func (m *Manager) clientFor(id uint64, scope domain.Scope, proxyURL, userAgent, accountIdentity string) (cachedClient, error) {
	return m.clientForWithOptions(id, scope, proxyURL, userAgent, accountIdentity, clientOptions{})
}

func (m *Manager) clientForWithOptions(id uint64, scope domain.Scope, proxyURL, userAgent, accountIdentity string, options clientOptions) (cachedClient, error) {
	cacheScope := scope
	if cacheScope == domain.ScopeWebAsset {
		cacheScope = domain.ScopeWeb
	}
	// Scope already separates Build from browser clients. Keep only a
	// digest of proxy credentials and defer singleflight formatting to misses.
	key := clientCacheKey{nodeID: id, scope: cacheScope}
	if proxyURL != "" || userAgent != "" {
		digest := sha256.Sum256([]byte(proxyURL + "\x00" + userAgent))
		key.fingerprint = string(digest[:])
	}
	for attempt := 0; attempt < clientCreationRetryLimit; attempt++ {
		if scope == domain.ScopeBuild {
			key.headerTimeout = time.Duration(m.buildHeaderTimeout.Load())
			if key.headerTimeout <= 0 {
				key.headerTimeout = settingsdomain.DefaultBuildResponseHeaderTimeout
			}
			key.environmentProxy = options.buildEnvironmentProxy
		}
		isolated := m.accountIsolated.Load()
		if options.requireAccountIsolation && !isolated {
			return cachedClient{}, errAccountConnectionIsolationDisabled
		}
		key.accountIdentity = ""
		if isolated {
			key.accountIdentity = strings.TrimSpace(accountIdentity)
			if key.accountIdentity == "" {
				key.accountIdentity = "shared"
			}
		}
		now := time.Now().UTC()
		m.clientMu.RLock()
		cached, cachedOK := m.clients[key]
		cleanupDue := m.lastClientCleanup.IsZero() || now.Sub(m.lastClientCleanup) >= clientCacheCleanupInterval
		touchDue := cachedOK && (cached.lastUsed.IsZero() || now.Sub(cached.lastUsed) >= clientCacheTouchInterval)
		m.clientMu.RUnlock()
		if cachedOK && !cleanupDue && !touchDue {
			return cached, nil
		}

		m.clientMu.Lock()
		stale := m.cleanupClientCacheLocked(now)
		if cached, ok := m.clients[key]; ok {
			cached.lastUsed = now
			m.clients[key] = cached
			m.clientMu.Unlock()
			closeRequestClients(stale)
			return cached, nil
		}
		m.clientMu.Unlock()
		closeRequestClients(stale)

		loadKey := fmt.Sprintf("%d:%s:%d:%t:%x:%s", key.nodeID, key.scope, key.headerTimeout, key.environmentProxy, key.fingerprint, key.accountIdentity)
		loaded, err, _ := m.clientLoads.Do(loadKey, func() (any, error) {
			return m.createAndCacheClient(key, proxyURL, userAgent)
		})
		if errors.Is(err, errClientCacheInvalidated) {
			continue
		}
		if err != nil {
			return cachedClient{}, err
		}
		return loaded.(cachedClient), nil
	}
	return cachedClient{}, errClientCacheInvalidated
}

func (m *Manager) createAndCacheClient(key clientCacheKey, proxyURL, userAgent string) (cachedClient, error) {
	now := time.Now().UTC()
	m.clientMu.Lock()
	stale := m.cleanupClientCacheLocked(now)
	if (key.accountIdentity != "") != m.accountIsolated.Load() {
		m.clientMu.Unlock()
		closeRequestClients(stale)
		return cachedClient{}, errClientCacheInvalidated
	}
	if cached, ok := m.clients[key]; ok {
		cached.lastUsed = now
		m.clients[key] = cached
		m.clientMu.Unlock()
		closeRequestClients(stale)
		return cached, nil
	}
	version := m.clientVersionLocked(key.nodeID)
	m.clientMu.Unlock()
	closeRequestClients(stale)

	value, err := m.buildCachedClient(key, proxyURL, userAgent)
	if err != nil {
		return cachedClient{}, err
	}
	value.lastUsed = time.Now().UTC()

	m.clientMu.Lock()
	stale = m.cleanupClientCacheLocked(value.lastUsed)
	if (key.accountIdentity != "") != m.accountIsolated.Load() {
		m.clientMu.Unlock()
		closeRequestClients(append(stale, value.client))
		return cachedClient{}, errClientCacheInvalidated
	}
	if cached, ok := m.clients[key]; ok {
		cached.lastUsed = value.lastUsed
		m.clients[key] = cached
		m.clientMu.Unlock()
		closeRequestClients(append(stale, value.client))
		return cached, nil
	}
	if m.clientVersionLocked(key.nodeID) != version || (key.scope == domain.ScopeBuild && time.Duration(m.buildHeaderTimeout.Load()) != key.headerTimeout) {
		m.clientMu.Unlock()
		closeRequestClients(append(stale, value.client))
		return cachedClient{}, errClientCacheInvalidated
	}
	stale = append(stale, m.ensureClientCacheCapacityLocked()...)
	m.clients[key] = value
	m.clientMu.Unlock()
	closeRequestClients(stale)
	return value, nil
}

func (m *Manager) buildCachedClient(key clientCacheKey, proxyURL, userAgent string) (cachedClient, error) {
	if key.scope == domain.ScopeBuild {
		var client requestClient
		var err error
		if key.environmentProxy {
			factory := m.newBuildEnvClient
			if factory == nil {
				factory = newBuildEnvironmentRequestClient
			}
			client, err = factory(key.headerTimeout)
		} else {
			factory := m.newBuildClient
			if factory == nil {
				factory = newBuildRequestClient
			}
			client, err = factory(proxyURL, key.headerTimeout)
		}
		if err != nil {
			return cachedClient{}, err
		}
		return cachedClient{client: client}, nil
	}
	factory := m.newBrowserClient
	if factory == nil {
		factory = newBrowserClient
	}
	client, err := factory(proxyURL, userAgent)
	if err != nil {
		return cachedClient{}, err
	}
	return cachedClient{client: client, browser: client}, nil
}

func newBuildRequestClient(proxyURL string, responseHeaderTimeout time.Duration) (requestClient, error) {
	return newBuildClient(proxyURL, responseHeaderTimeout)
}

func newBuildEnvironmentRequestClient(responseHeaderTimeout time.Duration) (requestClient, error) {
	return newBuildEnvironmentClient(responseHeaderTimeout)
}

func (m *Manager) cleanupClientCacheLocked(now time.Time) []requestClient {
	if m.clients == nil {
		m.clients = make(map[clientCacheKey]cachedClient)
	}
	if !m.lastClientCleanup.IsZero() && now.Sub(m.lastClientCleanup) < clientCacheCleanupInterval {
		return nil
	}
	m.lastClientCleanup = now
	var stale []requestClient
	for key, value := range m.clients {
		if !value.lastUsed.IsZero() && now.Sub(value.lastUsed) >= clientCacheIdleTTL {
			stale = append(stale, m.evictClientLocked(key, value))
		}
	}
	return stale
}

func (m *Manager) ensureClientCacheCapacityLocked() []requestClient {
	var stale []requestClient
	for len(m.clients) >= maxCachedClients {
		var oldestKey clientCacheKey
		var oldest cachedClient
		found := false
		for key, value := range m.clients {
			if !found || value.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest, found = key, value, true
			}
		}
		if !found {
			break
		}
		stale = append(stale, m.evictClientLocked(oldestKey, oldest))
	}
	return stale
}

func (m *Manager) evictClientLocked(key clientCacheKey, value cachedClient) requestClient {
	delete(m.clients, key)
	return value.client
}

func closeRequestClients(values []requestClient) {
	for _, value := range values {
		if value != nil {
			value.CloseIdleConnections()
		}
	}
}

func (m *Manager) clientVersionLocked(nodeID uint64) uint64 {
	return m.clientGeneration + m.clientVersions[nodeID]
}

func (m *Manager) invalidateClientVersionLocked(nodeID uint64) {
	if m.clientVersions == nil {
		m.clientVersions = make(map[uint64]uint64)
	}
	if _, exists := m.clientVersions[nodeID]; !exists && len(m.clientVersions) >= maxClientVersionEntries {
		// A generation bump invalidates in-flight creations before the tombstone map is reset.
		m.clientGeneration++
		clear(m.clientVersions)
	}
	m.clientVersions[nodeID]++
}

func (m *Manager) invalidateAllClientVersionsLocked() {
	m.clientGeneration++
	clear(m.clientVersions)
}

func (m *Manager) invalidateClientLocked(nodeID uint64) []requestClient {
	m.invalidateClientVersionLocked(nodeID)
	var stale []requestClient
	for key, cached := range m.clients {
		if key.nodeID != nodeID {
			continue
		}
		delete(m.clients, key)
		stale = append(stale, cached.client)
	}
	return stale
}

func (m *Manager) invalidateClientForScopeLocked(nodeID uint64, scope domain.Scope) []requestClient {
	m.invalidateClientVersionLocked(nodeID)
	if scope == domain.ScopeWebAsset {
		scope = domain.ScopeWeb
	}
	var stale []requestClient
	for key, cached := range m.clients {
		if key.nodeID != nodeID || key.scope != scope {
			continue
		}
		delete(m.clients, key)
		stale = append(stale, cached.client)
	}
	return stale
}
