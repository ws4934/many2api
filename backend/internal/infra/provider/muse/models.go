package muse

import (
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	modeldomain "github.com/chenyme/grok2api/backend/internal/domain/model"
)

const (
	modelChat   = "muse-spark"
	modelImage2 = account.MuseImage2
	modelVideo2 = account.MuseVideo2
)

// quotaModeWeekly is the weekly usage limit of the Settings → Usage panel,
// shared by chat, images and videos. It is not named "weekly": that mode has
// Grok Web special cases in the quota refresh queue.
const quotaModeWeekly = account.MuseWeekly

// Routes is the static Muse model catalog synced at startup.
func Routes() []modeldomain.Route {
	route := func(id string, capability modeldomain.Capability) modeldomain.Route {
		publicID, _ := modeldomain.NormalizePublicID(account.ProviderMuse, id)
		return modeldomain.Route{PublicID: publicID, Provider: account.ProviderMuse, UpstreamModel: id, Capability: capability, Origin: modeldomain.OriginCatalog, Enabled: true}
	}
	return []modeldomain.Route{
		route(modelChat, modeldomain.CapabilityChat),
		route(modelImage2, modeldomain.CapabilityImage),
		route(modelImage2, modeldomain.CapabilityImageEdit),
		route(modelVideo2, modeldomain.CapabilityVideo),
	}
}
