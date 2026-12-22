package cli

import (
	"net/http"
	"strings"
	"unicode/utf8"
)

// maxTextRunes is the longest free-text query value /api accepts, counted in
// characters (runes) after trimming. web/index.html shows the same number in
// its "N / 500" counter (TEXT_MAX) and sets maxlength="500" on the search box.
// The /mcp tools keep their own, stricter mcpMaxRunes.
const maxTextRunes = 500

// textLimitParams are the query parameters that carry user-typed text: device
// for search, signals, dossier, trend, failure-modes and devices; a and b for
// compare.
var textLimitParams = []string{"device", "a", "b"}

// withTextLimit answers 400 for any /api request whose text parameter is over
// maxTextRunes, before a handler, a command or an upstream call runs. One
// middleware instead of a check per handler, so a new route cannot forget it.
// Only /api/ paths are checked: /mcp has its own limit, /csp-report takes no
// text parameter.
func withTextLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			q := r.URL.Query()
			for _, name := range textLimitParams {
				if utf8.RuneCountInString(strings.TrimSpace(q.Get(name))) > maxTextRunes {
					writeJSONError(w, http.StatusBadRequest, name+" is too long (max 500 characters)")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
