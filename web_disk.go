//go:build !embedweb

package main

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"llama_proxy/internal/httpx"
)

// handleUI serves the frontend from the on-disk web/ directory.
// Use `go build -tags embedweb` to embed the frontend into the binary instead.
func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/_proxy")
	if p == "" {
		p = "/"
	}
	w.Header().Set("Cache-Control", "no-cache")

	if !s.uiHostAllowed(r) {
		// 报错带上实际 Host 与配置提示：浏览器直接访问时能看到"该加哪个 Host 到白名单"。
		httpx.WriteJSON(w, http.StatusForbidden, map[string]any{
			"error":   "forbidden",
			"host":    httpx.HostOnly(r.Host),
			"message": fmt.Sprintf("ui access not allowed for host %q; add it to server.ui_allowed_hosts in config.yaml", httpx.HostOnly(r.Host)),
		})
		return
	}

	webPath, ok := webAssetPath(p)
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid path"})
		return
	}
	// 二次防线：解析后必须仍落在 web 目录内（防路径穿越）。
	if err := assertInsideWebRoot(webPath); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid path"})
		return
	}
	http.ServeFile(w, r, webPath)
}

// webAssetPath 把 UI 路由映射到 web 目录下的文件路径；非法路径返回 ok=false。
func webAssetPath(p string) (string, bool) {
	switch {
	case p == "/" || p == "/ui":
		return "web/index.html", true
	case p == "/favicon.svg" || p == "/favicon.ico":
		return "web/favicon.svg", true
	case strings.HasPrefix(p, "/ui/"):
		clean := filepath.Clean(strings.TrimPrefix(p, "/ui"))
		if strings.Contains(clean, "..") {
			return "", false
		}
		return filepath.Join("web", clean), true
	case strings.HasPrefix(p, "/assets/"):
		clean := filepath.Clean(p)
		if strings.Contains(clean, "..") {
			return "", false
		}
		return filepath.Join("web", clean), true
	default:
		return "web/index.html", true
	}
}

// errWebAssetEscapesRoot 静态错误：解析后的资源路径逃出 web 目录。
var errWebAssetEscapesRoot = errors.New("asset path escapes web root")

// assertInsideWebRoot 校验解析后的文件路径仍落在 web 目录内（防路径穿越）。
func assertInsideWebRoot(rel string) error {
	root, err := filepath.Abs("web")
	if err != nil {
		return fmt.Errorf("resolve web root: %w", err)
	}
	abs, err := filepath.Abs(rel)
	if err != nil {
		return fmt.Errorf("resolve asset path: %w", err)
	}
	if abs != root && !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return fmt.Errorf("%w: %q", errWebAssetEscapesRoot, rel)
	}
	return nil
}
