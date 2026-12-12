package web

import (
	"context"
	"net/http"

	"diskyard/internal/auth"
	"diskyard/internal/store"
)

// LocalHandler serves the API to a caller on this machine that already holds
// the database and the agent socket (the command line, the stdio MCP server),
// as principal p. Requests go through the same routes as remote ones, so they
// get the same validation, the same refusals and the same audit log entries,
// recorded under p.Actor. Authentication is skipped: being able to open the
// database is the credential, as it was for V1's command line.
func (s *Server) LocalHandler(p auth.Principal) http.Handler {
	h := s.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A local request carries no cookie or bearer token, so the
		// principal set here is the one the routes see.
		r.Header.Del("Authorization")
		r.Header.Del("Cookie")
		ctx := context.WithValue(store.WithActor(r.Context(), p.Actor), principalKey{}, p)
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}
