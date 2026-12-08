package linking

import (
	"errors"
	"net/http"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/web"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalcli"
)

// Routes adds linking a device, and its progress, to the web server.
func (m *Manager) Routes(srv *web.Server) {
	h := &handlers{m: m, srv: srv}
	srv.Handle("POST /api/account/devices", h.link)
	srv.Handle("GET /api/account/devices/link", h.status)
}

type handlers struct {
	m   *Manager
	srv *web.Server
}

func (h *handlers) link(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URI string `json:"uri"`
	}
	if err := web.ReadJSON(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.m.Link(r.Context(), req.URI); err != nil {
		h.fail(w, r, err)
		return
	}
	web.WriteJSON(w, h.m.Status())
}

func (h *handlers) status(w http.ResponseWriter, r *http.Request) {
	web.WriteJSON(w, h.m.Status())
}

// fail shows the person linking what they can do something about, and signal-cli's refusals as they are.
func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	var userErr UserError
	if errors.As(err, &userErr) || errors.Is(err, ErrBusy) || errors.Is(err, ErrNotLoggedIn) || errors.Is(err, ErrLinked) ||
		errors.Is(err, signalcli.ErrSecretsUnavailable) || signalcli.IsRPCError(err) {
		err = web.BadRequest(err.Error())
	}
	h.srv.Fail(w, r, err)
}
