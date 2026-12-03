package surplus

import (
	"encoding/json"
	"net/http"
)

func (f *Fake) controlRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /_control/surplus/{name}", func(w http.ResponseWriter, r *http.Request) {
		var s Script
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&s); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "", "fake: decode script: "+err.Error())
			return
		}
		f.SetScript(r.PathValue("name"), s)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /_control/surplus/{name}/paths", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, f.Paths(r.PathValue("name")))
	})
	mux.HandleFunc("GET /_control/surplus/{name}/headers", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, f.Headers(r.PathValue("name")))
	})
	mux.HandleFunc("GET /_control/surplus/{name}/requests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, f.Requests(r.PathValue("name")))
	})
	mux.HandleFunc("POST /_control/surplus/{name}/reset", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		delete(f.instances, r.PathValue("name"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /_control/reset", func(w http.ResponseWriter, _ *http.Request) {
		f.Reset()
		w.WriteHeader(http.StatusNoContent)
	})
}
