package api

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/store"
)

type mutation func(http.ResponseWriter, *http.Request, string, *config.Client, *store.Fence)

// Distinct routes fail closed on older servers that ignore unknown headers.
func (s *Server) lifecycle(mux *http.ServeMux) {
	register := func(method, path string, h mutation, revision bool) {
		mux.HandleFunc(method+" /v1"+path, s.auth(func(w http.ResponseWriter, r *http.Request, client string, cl *config.Client) {
			if cl.LifecycleScopeKey != "" {
				writeErr(w, http.StatusForbidden, "FENCE_REQUIRED", "use the fenced lifecycle API")
				return
			}
			h(w, r, client, cl, nil)
		}))
		mux.HandleFunc(method+" /v1/fenced"+path, s.fenced(h, revision, false))
	}
	register("POST", "/sandboxes", s.create, false)
	register("DELETE", "/sandboxes/{id}", s.delete, false)
	register("PATCH", "/sandboxes/{id}/metadata", s.patchMetadata, false)
	register("POST", "/sandboxes/{id}/pause", s.pause, true)
	register("POST", "/sandboxes/{id}/resume", s.resume, true)
	register("POST", "/sandboxes/{id}/renew-expiration", s.renew, false)
	mux.HandleFunc("POST /v1/fenced/barrier", s.fenced(s.barrier, false, true))
	mux.HandleFunc("POST /v1/fenced/sandboxes/{id}/invalidate", s.fenced(s.invalidate, true, false))
}

func singleHeader(r *http.Request, name string) string {
	values := r.Header.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func (s *Server) fenced(h mutation, revision, barrier bool) http.HandlerFunc {
	return s.auth(func(w http.ResponseWriter, r *http.Request, client string, cl *config.Client) {
		if cl.LifecycleScopeKey == "" {
			writeErr(w, http.StatusForbidden, "FENCE_DISABLED", "fenced lifecycle is disabled")
			return
		}
		f := store.Fence{Client: client, ScopeKey: cl.LifecycleScopeKey, Scope: singleHeader(r, "X-Sandbox-Scope"), Runtime: singleHeader(r, "X-Sandbox-Runtime")}
		var err error
		f.Term, err = strconv.ParseInt(singleHeader(r, "X-Sandbox-Term"), 10, 64)
		if err != nil || f.Term <= 0 || f.Scope == "" || len(f.Scope) > 1024 || strings.TrimSpace(f.Scope) != f.Scope {
			writeErr(w, 400, "INVALID_REQUEST", "a scope and positive lifecycle term are required")
			return
		}
		if !barrier && !slices.Contains(cl.Runtimes, f.Runtime) {
			writeErr(w, 403, "FORBIDDEN", "runtime is not available to this client")
			return
		}
		if revision {
			f.Revision, err = strconv.ParseInt(singleHeader(r, "X-Sandbox-Revision"), 10, 64)
			if err != nil || f.Revision <= 0 {
				writeErr(w, 400, "INVALID_REQUEST", "a positive lifecycle revision is required")
				return
			}
		}
		h(w, r, client, cl, &f)
	})
}

func (s *Server) barrier(w http.ResponseWriter, r *http.Request, _ string, _ *config.Client, f *store.Fence) {
	if err := s.st.Barrier(r.Context(), *f); err != nil {
		s.mutationError(w, "advance lifecycle term", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) invalidate(w http.ResponseWriter, r *http.Request, _ string, _ *config.Client, f *store.Fence) {
	if err := s.st.Invalidate(r.Context(), *f, r.PathValue("id")); err != nil {
		s.mutationError(w, "invalidate lifecycle revision", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) transition(w http.ResponseWriter, r *http.Request, f *store.Fence, sb *store.Sandbox, to string) {
	if !f.Matches(sb) {
		writeErr(w, 404, "NOT_FOUND", "sandbox not found")
		return
	}
	if to == store.Resuming && sb.State == store.Paused {
		rt := s.rts.Get(sb.Runtime)
		if rt == nil {
			writeErr(w, 503, "RUNTIME_UNHEALTHY", "runtime unavailable")
			return
		}
		if !s.healthy(w, rt) {
			return
		}
	}
	if err := s.st.FencedTransition(r.Context(), *f, sb.ID, to); err != nil {
		s.mutationError(w, "change lifecycle state", err)
		return
	}
	s.log.Info("fenced transition", "audit", true, "sandbox", sb.ID, "client", sb.Client, "state", to)
	s.eng.Nudge()
	if to == store.Stopping {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusAccepted)
	}
}

func (s *Server) mutationError(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, store.ErrStaleTerm):
		writeErr(w, 412, "STALE_TERM", "lifecycle term is not current")
	case errors.Is(err, store.ErrStaleRevision):
		writeErr(w, 412, "STALE_REVISION", "lifecycle state or revision changed")
	case errors.Is(err, store.ErrCreateGone):
		writeErr(w, 410, "CREATE_GONE", "created sandbox ended")
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "NOT_FOUND", "sandbox not found")
	default:
		s.internal(w, what, err)
	}
}
