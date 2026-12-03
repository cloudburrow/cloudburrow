package admin

import (
	"net/http"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// GET /admin/ports (#2376): the instance's port range and the ports of it
// handed out now, by the one allocator every self-chosen port comes from.
// A resource that is created and deleted leaves the set as it found it;
// `TestEveryListenerIsInThePortRange` compares the two. GET /admin/instance
// carries the same, which the console's Instance page shows.
func (a *API) portRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/ports", a.authorized(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, portrange.Usage())
	}))
}
