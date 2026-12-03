package reconcile

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
)

// oauthRulePriorityBase is the priority of the first OAuth routing rule; rule i takes oauthRulePriorityBase+i. They
// stay below RulePriorityBase, so no alias rule ever takes one. An OAuth rule matches "<name>/..." and an alias name
// never starts with a provider name, so the order against alias rules does not matter.
const oauthRulePriorityBase = 100

// OAuthKeyID is the id (and name) of the OAuth engine's one key in the front door.
const OAuthKeyID = "remora-oauth-key"

// oauthKeyModels restricts the OAuth engine's key to subscription-prefixed models so the front door's catalog
// resolver never treats remora-oauth as a wildcard candidate or inferred fallback for bare models.
func oauthKeyModels() []string {
	provs := cliproxyapi.Providers()
	out := make([]string, 0, len(provs))
	for _, p := range provs {
		out = append(out, "regex:"+regexp.QuoteMeta(p.Name)+"/.+")
	}
	return out
}

// oauthAllowed are the request types the front door may send to the OAuth engine. /v1/messages needs none of its
// own: the front door turns it into a Responses request. list_models is left out on purpose: with it, the front door
// gates every model against the list it fetched, which goes stale as accounts are added, and refuses the rest.
var oauthAllowed = []string{"chat_completion", "chat_completion_stream", "responses", "responses_stream"}

// OAuthProvider is the OAuth engine as the front door's internal custom provider. engineURL has no /v1: the front
// door appends /v1/... itself. The engine listens on loopback, so private networks are allowed.
func OAuthProvider(clientKey, engineURL string) InternalProvider {
	return InternalProvider{
		Provider: bifrost.Provider{
			Name:                bifrost.OAuthProvider,
			BaseType:            "openai",
			BaseURL:             engineURL,
			AllowPrivateNetwork: true,
			AllowedRequests:     append([]string(nil), oauthAllowed...),
			// A subscription model can think for many minutes before its first token; 600 s cut those requests off.
			RequestTimeout: 30 * time.Minute,
		},
		Keys: []bifrost.Key{{ID: OAuthKeyID, Name: OAuthKeyID, Value: clientKey, Models: oauthKeyModels(), Enabled: true}},
	}
}

// OAuthRules returns one routing rule per subscription provider: a request for "<name>/<model>" goes to the OAuth
// engine with the incoming model, which the engine routes by its credential prefix. Each rule has its own priority
// below RulePriorityBase.
func OAuthRules() []bifrost.RoutingRule {
	provs := cliproxyapi.Providers()
	out := make([]bifrost.RoutingRule, 0, len(provs))
	for i, p := range provs {
		out = append(out, bifrost.RoutingRule{
			Name:     bifrost.OAuthProvider + "-" + p.Name,
			CEL:      "model.startsWith(" + strconv.Quote(p.Name+"/") + ")",
			Target:   bifrost.Route{Provider: bifrost.OAuthProvider},
			Priority: oauthRulePriorityBase + i,
		})
	}
	return out
}

// OAuthReserved returns every subscription provider name, for Reconciler.Reserved.
func OAuthReserved() []string {
	provs := cliproxyapi.Providers()
	out := make([]string, 0, len(provs))
	for _, p := range provs {
		out = append(out, p.Name)
	}
	return out
}

// ToEngineTarget maps an alias target to the internal provider for OAuth or the speech adapter.
func ToEngineTarget(t alias.Target) alias.Target {
	if t.Provider == SonioxProviderName {
		t.Provider = bifrost.SonioxProvider
		return t
	}
	if _, ok := cliproxyapi.ProviderByName(t.Provider); ok {
		return alias.Target{Provider: bifrost.OAuthProvider, Model: t.Provider + "/" + t.Model}
	}
	return t
}

// FromEngineTarget is ToEngineTarget's inverse: remora-oauth "<name>/<model>" maps to {name, model} only when <name>
// is a real subscription provider (otherwise {oauth, engineModel}), remora-soniox maps to soniox, and any other
// provider keeps its name.
func FromEngineTarget(engineProvider, engineModel string) alias.Target {
	if engineProvider != bifrost.OAuthProvider {
		return alias.Target{Provider: bifrost.PublicProvider(engineProvider), Model: engineModel}
	}
	if name, model, ok := strings.Cut(engineModel, "/"); ok && name != "" && model != "" {
		if _, sub := cliproxyapi.ProviderByName(name); sub {
			return alias.Target{Provider: name, Model: model}
		}
	}
	return alias.Target{Provider: "oauth", Model: engineModel}
}
