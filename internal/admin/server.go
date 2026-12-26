package admin

import (
	"embed"
	"encoding/json"
	"io"
	"net/http"
	"strings"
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
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, a.State())
	})
	mux.HandleFunc("/api/check-port", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("/api/apply", func(w http.ResponseWriter, r *http.Request) {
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
		if !res.OK {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, res)
	})
	mux.HandleFunc("/api/test", func(w http.ResponseWriter, r *http.Request) {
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
		if !res.OK && res.Error != "" && len(res.Steps) == 0 {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, res)
	})
	return mux
}

func (a *Admin) ForCurrentPort() (int, error) {
	// Small helper kept separate so check-port does not need to expose config internals.
	state := a.State()
	if state.Proxy.Port > 0 {
		return state.Proxy.Port, nil
	}
	return 0, io.EOF
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式不正确"})
		return false
	}
	return true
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

var _ = strings.TrimSpace
