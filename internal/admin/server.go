package admin

import (
	"embed"
	"encoding/json"
	"net/http"
)

//go:embed web/index.html
var webFS embed.FS

func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		b, err := webFS.ReadFile("web/index.html")
		if err != nil {
			http.Error(w, "admin page missing", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	})

	// Authentication endpoints: deliberately outside the session middleware.
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		a.handleSession(w, r)
	})
	mux.HandleFunc("/api/login", func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		a.handleLogin(w, r)
	})
	mux.HandleFunc("/api/setup", func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		a.handleSetup(w, r)
	})
	mux.HandleFunc("/api/forgot/question", func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		a.handleRecoveryQuestion(w, r)
	})
	mux.HandleFunc("/api/forgot/reset", func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		a.handleRecoveryReset(w, r)
	})
	mux.HandleFunc("/api/logout", func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		a.handleLogout(w, r)
	})

	mux.HandleFunc("/api/state", a.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.State())
	}))
	mux.HandleFunc("/api/check-port", a.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		var req struct {
			Port int `json:"port"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		current := 0
		if cfg, err := a.ForCurrentPort(); err == nil {
			current = cfg
		}
		ok, msg := a.checkPort(req.Port, current)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "port": req.Port, "available": ok, "message": msg})
	}))
	mux.HandleFunc("/api/apply", a.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		var req ApplyRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		res := a.Apply(req)
		status := http.StatusOK
		if res.Busy {
			status = http.StatusConflict
		} else if !res.OK {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, res)
	}))
	mux.HandleFunc("/api/test", a.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		var req TestRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		res := a.Test(req)
		status := http.StatusOK
		if res.Busy {
			status = http.StatusConflict
		} else if !res.OK && res.Error != "" && len(res.Steps) == 0 {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, res)
	}))
	mux.HandleFunc("/api/traffic/reset", a.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		var req struct {
			Node  string `json:"node"`
			Scope string `json:"scope"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		ts, err := a.ResetTraffic(req.Node, req.Scope)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "traffic": ts})
	}))
	return mux
}

func (a *Admin) ForCurrentPort() (int, error) {
	// Small helper kept separate so check-port does not need to expose config internals.
	st := a.State()
	if st.Proxy.Port > 0 {
		return st.Proxy.Port, nil
	}
	return 0, http.ErrNoLocation
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeJSONBody(w, r, dst, adminMaxBodyBytes)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	b, err := json.Marshal(v)
	if err == nil {
		_, _ = w.Write(b)
	}
}
