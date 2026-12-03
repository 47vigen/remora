package control

import "net/http"

// Route names, matched under /u/{upstream}.
const (
	RouteOpenAIChat           = "openai.chat"                  // POST /v1/chat/completions
	RouteOpenAIEmbeddings     = "openai.embeddings"            // POST /v1/embeddings
	RouteOpenAITranscriptions = "openai.transcriptions"        // POST /v1/audio/transcriptions
	RouteOpenAIDecisions      = "openai.decisions"             // POST /v1/decisions
	RouteOpenAIResponses      = "openai.responses"             // POST /v1/responses
	RouteModels               = "models"                       // GET  /v1/models
	RouteOpenRouterAuthKey    = "openrouter.auth_key"          // GET  /v1/auth/key
	RouteSonioxFileCreate     = "soniox.files.create"          // POST /v1/files
	RouteSonioxFileList       = "soniox.files.list"            // GET  /v1/files
	RouteSonioxFileDelete     = "soniox.files.delete"          // DELETE /v1/files/{id}
	RouteSonioxTxCreate       = "soniox.transcriptions.create" // POST /v1/transcriptions
	RouteSonioxTxList         = "soniox.transcriptions.list"   // GET  /v1/transcriptions
	RouteSonioxTxGet          = "soniox.transcriptions.get"    // GET  /v1/transcriptions/{id}
	RouteSonioxTxDelete       = "soniox.transcriptions.delete" // DELETE /v1/transcriptions/{id}
	RouteSonioxTranscript     = "soniox.transcript.get"        // GET  /v1/transcriptions/{id}/transcript
	RouteTypeSafeSystemOne    = "typesafe.systemone"           // POST /v1/systemone

	RouteQuotaAntigravitySummary  = "quota.antigravity.summary"  // POST /v1internal:retrieveUserQuotaSummary
	RouteQuotaAntigravityLoad     = "quota.antigravity.load"     // POST /v1internal:loadCodeAssist
	RouteQuotaAntigravityManifest = "quota.antigravity.manifest" // GET  /manifest/latest-arm64-mac.yml
	RouteQuotaCodexUsage          = "quota.codex.usage"          // GET  /backend-api/wham/usage
	RouteQuotaClaudeUsage         = "quota.claude.usage"         // GET  /api/oauth/usage

	RoutePricesCatalog = "prices.catalog" // GET  /api.json
)

// routeSpec binds a route name to its method and path below /u/{upstream}.
type routeSpec struct {
	name   string
	method string
	path   string
}

// routeTable lists every fake route. Each later plan adds default behaviour
// for its routes through New; the table itself is the full contract.
func routeTable() []routeSpec {
	return []routeSpec{
		{RouteOpenAIChat, http.MethodPost, "/v1/chat/completions"},
		{RouteOpenAIEmbeddings, http.MethodPost, "/v1/embeddings"},
		{RouteOpenAITranscriptions, http.MethodPost, "/v1/audio/transcriptions"},
		{RouteOpenAIDecisions, http.MethodPost, "/v1/decisions"},
		{RouteOpenAIResponses, http.MethodPost, "/v1/responses"},
		{RouteModels, http.MethodGet, "/v1/models"},
		{RouteOpenRouterAuthKey, http.MethodGet, "/v1/auth/key"},
		{RouteSonioxFileCreate, http.MethodPost, "/v1/files"},
		{RouteSonioxFileList, http.MethodGet, "/v1/files"},
		{RouteSonioxFileDelete, http.MethodDelete, "/v1/files/{id}"},
		{RouteSonioxTxCreate, http.MethodPost, "/v1/transcriptions"},
		{RouteSonioxTxList, http.MethodGet, "/v1/transcriptions"},
		{RouteSonioxTxGet, http.MethodGet, "/v1/transcriptions/{id}"},
		{RouteSonioxTxDelete, http.MethodDelete, "/v1/transcriptions/{id}"},
		{RouteSonioxTranscript, http.MethodGet, "/v1/transcriptions/{id}/transcript"},
		{RouteTypeSafeSystemOne, http.MethodPost, "/v1/systemone"},
		{RouteQuotaAntigravitySummary, http.MethodPost, "/v1internal:retrieveUserQuotaSummary"},
		{RouteQuotaAntigravityLoad, http.MethodPost, "/v1internal:loadCodeAssist"},
		{RouteQuotaAntigravityManifest, http.MethodGet, "/manifest/latest-arm64-mac.yml"},
		{RouteQuotaCodexUsage, http.MethodGet, "/backend-api/wham/usage"},
		{RouteQuotaClaudeUsage, http.MethodGet, "/api/oauth/usage"},
		{RoutePricesCatalog, http.MethodGet, "/api.json"},
	}
}
