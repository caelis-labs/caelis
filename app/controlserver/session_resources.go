package controlserver

import (
	"net/http"

	"github.com/caelis-labs/caelis/control/appserver"
)

func (s *Server) sessionResourceRoutes() {
	service := s.config.Services.SessionProfiles
	if service == nil {
		return
	}
	s.mux.HandleFunc("GET "+apiPrefix+"/sessions/{session_id}/resources/{resource_id}/content", func(w http.ResponseWriter, r *http.Request) {
		_, scope, ok := s.requireSessionScope(w, r)
		if !ok {
			return
		}
		resource, data, err := service.Store().ReadResource(r.Context(), scope, r.PathValue("session_id"), r.PathValue("resource_id"))
		writeJSONResult(w, appserver.SessionResourceContent{Resource: resource, Data: data}, err)
	})
}
