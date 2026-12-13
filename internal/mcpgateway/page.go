package mcpgateway

import "net/http"

// ServePage sends the old standalone page's address to the gateway page in
// the management panel, which links accounts with the panel's own login.
func ServePage(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, PanelPath, http.StatusFound)
}
