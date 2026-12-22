package register

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

const (
	proxyProbeTimeout  = 4 * time.Second
	maxProbeSIDChanges = 2
)

// A probe never carries an HTTP response or a rendered proxy credential.
type ProxyCheckEvent struct {
	Step  string
	Name  string
	Cause error
}

func (reg *RegistrationState) reportProbe(step string, cause error) error {
	if reg.ProxyCheck == nil {
		return nil
	}
	return reg.ProxyCheck(ProxyCheckEvent{Step: step, Name: reg.TaskProxy.GroupName, Cause: cause})
}

type probeRecovery uint8

const (
	stopProbe probeRecovery = iota
	tryBackup
	tryNewSID
)

// Separate network failures from invalid credentials, policy refusals,
// unsupported protocols and certificate errors. Only the former may fail over.
func probeFailure(err error, phases []egress.ConnectionPhase) (*ConnectionFailure, probeRecovery) {
	code := ConnectionErrorCode(err, true)
	retry := stopProbe
	switch code {
	case "muse_proxy_timeout", "muse_proxy_eof", "muse_proxy_reset":
		retry = tryNewSID
		code = "muse_proxy_probe_" + code[len("muse_proxy_"):]
	case "muse_proxy_refused", "muse_proxy_unreachable", "muse_proxy_connect_502", "muse_proxy_connect_503", "muse_proxy_connect_504":
		retry = tryNewSID
	case "muse_proxy_dns_failed":
		retry = tryBackup
		code = "muse_proxy_probe_dns_failed"
	case "muse_proxy_tls_failed":
		code = "muse_proxy_probe_tls_failed"
	case "muse_proxy_socks_failed":
		// x/net/socks returns these replies as plain errors inside net.OpError.
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "socks connect" && op.Err != nil {
			switch op.Err.Error() {
			case "general SOCKS server failure", "network unreachable", "host unreachable", "connection refused", "TTL expired":
				retry = tryNewSID
			}
		}
	case "":
		code = "muse_proxy_probe_failed"
	}
	// Changing a username cannot help when the gateway never saw it.
	if retry == tryNewSID && len(phases) > 0 {
		switch phases[len(phases)-1].Stage {
		case "connection", "dns", "tcp", "proxy_tls":
			retry = tryBackup
		}
	}
	failure := regErr(http.StatusBadGateway, code, "代理出网预检失败", false)
	return &ConnectionFailure{error: failure, Phases: phases}, retry
}

func (r *Registrar) checkProxy(ctx context.Context, reg *RegistrationState, step string) (probeRecovery, error) {
	if err := reg.reportProbe(step, nil); err != nil {
		return stopProbe, err
	}
	budget := proxyProbeTimeout
	if r.cfg.Timeout > 0 {
		budget = min(budget, r.cfg.Timeout)
	}
	check, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// Resolve the actual task lease, not the proxy library's test identity.
	ua := r.identity(reg).userAgent(r.chromeVersion())
	lease, err := r.acquire(infraegress.WithUserAgent(check, ua), reg)
	var phases []egress.ConnectionPhase
	if err == nil {
		phases, err = r.cfg.ProxyProbe.Check(check, lease)
		lease.Release()
	}
	if ctx.Err() != nil {
		return stopProbe, ctx.Err()
	}
	if err == nil {
		return stopProbe, reg.reportProbe("proxy_ready", nil)
	}
	failure, retry := probeFailure(err, phases)
	if err := reg.reportProbe("proxy_unavailable", failure); err != nil {
		return stopProbe, err
	}
	return retry, failure
}

// Only a new, uncommitted route may change. A successful check is scoped
// to one concrete proxy + SID; changing either invalidates it immediately.
func (reg *RegistrationState) freshRoute() bool {
	return !reg.savedLogin && !reg.Existing && reg.WaterfallID == "" && !reg.OTPSendAttempted
}

func (reg *RegistrationState) canRetryProbe() bool {
	return reg.canRotateSID() || (reg.RetryProxySID && reg.TaskProxy.Sticky)
}

// PreflightHome gates the one initial home GET on a verified proxy tunnel.
// openHome consumes this navigation exactly once, including its cookies.
func (r *Registrar) PreflightHome(ctx context.Context, reg *RegistrationState, backups []TaskProxy, switched func(TaskProxy, TaskProxy, error)) error {
	if reg.homeReady {
		return nil
	}
	proxied := reg.TaskProxy != nil && reg.TaskProxy.EncryptedProxyURL != ""
	step := ""
	if proxied {
		step = "proxy_check"
	}
	nextBackup := func(cause error) bool {
		if !reg.freshRoute() || len(backups) == 0 || backups[0].EncryptedProxyURL == "" {
			return false
		}
		from, to := r.applyProxySwitch(reg, backups[0])
		backups = backups[1:]
		if switched != nil {
			switched(from, to, cause)
		}
		step = "proxy_check"
		return true
	}

	retried := false
	changes := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if step != "" {
			retry, err := r.checkProxy(ctx, reg, step)
			if err != nil {
				if retry == stopProbe || !reg.freshRoute() || ctx.Err() != nil {
					return err
				}
				if retry == tryNewSID && changes < maxProbeSIDChanges && reg.canRetryProbe() {
					changes++
					r.rotateAffinity(reg)
					step = "proxy_sid_retry"
					continue
				}
				if nextBackup(err) {
					continue
				}
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			step = ""
		}
		resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/", "html", nil, nil)
		if err == nil {
			if resp.StatusCode != http.StatusOK {
				return startHTTPError(resp, body, "muse_home_failed")
			}
			reg.Cookies = seedRegistrationCookies(reg.Cookies)
			reg.step("home")
			reg.homeReady = true
			return nil
		}
		if ctx.Err() != nil || !proxied {
			return err
		}
		var failure *RegistrationError
		var wire *ConnectionFailure
		if !retried && errors.As(err, &wire) && errors.As(err, &failure) {
			untouched := resp == nil && wire.beforeResponse()
			canSwitch := untouched && reg.freshRoute() && reg.canRotateSID()
			eof := failure.Code == "muse_proxy_eof" && canSwitch
			timeout := failure.Code == "muse_proxy_timeout" && (resp == nil || resp.StatusCode == http.StatusOK)
			if eof || timeout {
				if !untouched {
					backups = nil
				}
				if !waitForProxyRotation(ctx) {
					return ctx.Err()
				}
				retried = true
				switch {
				case eof:
					r.rotateSID(reg, "home_eof")
					reg.step("home_eof_sid_retry")
					step = "proxy_check"
				case canSwitch:
					r.rotateSID(reg, "home_timeout")
					reg.step("home_sid_retry")
					step = "proxy_check"
				default:
					reg.step("home_retry")
				}
				continue
			}
		}
		if resp != nil || !failedProxyDial(err) || !nextBackup(err) {
			return err
		}
	}
}
