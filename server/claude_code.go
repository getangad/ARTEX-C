package server

import (
	"log/slog"
	"net/http"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/claudecode"
)

// claudeCodeView is all the browser learns about the login. URL is present only
// while a sign-in waits for the browser.
type claudeCodeView struct {
	Status claudecode.Status `json:"status"`
	Login  claudecode.Login  `json:"login"`
	// LoginError says why a sign-in cannot be started, such as a stopped service.
	LoginError string `json:"login_error,omitempty"`
}

func (s *Server) claudeCode(w http.ResponseWriter) *claudecode.Runtime {
	rt := claudecode.Default()
	if rt == nil {
		writeErr(w, http.StatusServiceUnavailable, "claude code is not available on this server")
	}
	return rt
}

func (s *Server) writeClaudeCode(w http.ResponseWriter, r *http.Request, rt *claudecode.Runtime, force bool) {
	var v claudeCodeView
	login, err := rt.Logins().Current(r.Context())
	if err != nil {
		v.LoginError = err.Error()
	}
	v.Login = login
	// The sign-in may have run in another process, which this one's cache missed.
	v.Status = rt.Status(r.Context(), force || (login.State == claudecode.LoginSucceeded && !rt.SignedInCached()))
	if v.Status.State == claudecode.SignedIn && login.State == claudecode.LoginSucceeded && s.claudeLogin.Swap(login.ID) != login.ID {
		s.resetClaudeHealth()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

// resetClaudeHealth lets the failover pool use Claude Code profiles again at once:
// calls made while signed out may have put them in a cooldown of up to 30 minutes.
func (s *Server) resetClaudeHealth() {
	if s.m == nil || s.m.pg == nil || s.llmHealth == nil {
		return
	}
	profiles, err := s.m.pg.ListProfiles()
	if err != nil {
		slog.Warn("[claude-code] cannot reset the profiles' health", "err", err)
		return
	}
	for _, p := range profiles {
		if p.Format == string(agent.FormatClaudeCode) {
			s.llmHealth.Reset(p.ID)
		}
	}
}

func (s *Server) getClaudeCode(w http.ResponseWriter, r *http.Request) {
	if rt := s.claudeCode(w); rt != nil {
		s.writeClaudeCode(w, r, rt, r.URL.Query().Get("refresh") == "1")
	}
}

func (s *Server) startClaudeCodeLogin(w http.ResponseWriter, r *http.Request) {
	rt := s.claudeCode(w)
	if rt == nil {
		return
	}
	login, err := rt.Logins().Start(r.Context())
	if err != nil {
		writeErr(w, claudecode.LoginErrorStatus(err), err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, login)
}

func (s *Server) cancelClaudeCodeLogin(w http.ResponseWriter, r *http.Request) {
	rt := s.claudeCode(w)
	if rt == nil {
		return
	}
	login, err := rt.Logins().Cancel(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, claudecode.LoginErrorStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, login)
}

func (s *Server) logoutClaudeCode(w http.ResponseWriter, r *http.Request) {
	rt := s.claudeCode(w)
	if rt == nil {
		return
	}
	if err := rt.SignOut(r.Context()); err != nil {
		slog.Error("[claude-code] sign-out failed", "err", err)
		writeErr(w, http.StatusInternalServerError, "claude could not sign out")
		return
	}
	s.writeClaudeCode(w, r, rt, true)
}
