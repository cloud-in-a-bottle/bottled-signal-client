package history

import (
	"net/http"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/web"
)

// Routes adds receiving the history's progress to the web server.
func (m *Manager) Routes(srv *web.Server) {
	srv.Handle("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		web.WriteJSON(w, m.Status())
	})
}
