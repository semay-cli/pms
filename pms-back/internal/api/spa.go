package api

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
)

// mountUI serves the built UI (UI_DIR, i.e. pms-ui/dist) as a single-page app
// from this server, so production needs no separate web server:
//
//   - existing files are served as they are; Vite's content-hashed files under
//     /assets/ are cached for a year, everything else is revalidated;
//   - any other GET/HEAD outside /api/ gets index.html (client-side routes such
//     as /workflows/x or /auth/callback);
//   - /api/* is never answered with the page: unknown API paths stay JSON 404s.
func (s *Server) mountUI(app *fiber.App) {
	dir := strings.TrimSpace(s.Cfg.UIDir)
	if dir == "" {
		return
	}
	abs, err := filepath.Abs(dir)
	if err == nil {
		dir = abs
	}
	index := filepath.Join(dir, "index.html")
	if _, err := os.Stat(index); err != nil {
		s.Log.Warn("UI_DIR is set but has no index.html; the UI is not served (build it with: cd pms-ui && npm run build)",
			zap.String("ui_dir", dir))
		return
	}
	s.Log.Info("serving the UI from this server", zap.String("ui_dir", dir))

	app.Use(func(c *fiber.Ctx) error {
		if c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead {
			return c.Next()
		}
		p := c.Path()
		if p == "/api" || strings.HasPrefix(p, "/api/") {
			return c.Next()
		}
		// Clean against "/" first so ".." can never leave dir.
		rel := filepath.Clean("/" + strings.TrimPrefix(p, "/"))
		file := filepath.Join(dir, filepath.FromSlash(rel))
		securityHeaders(c)
		if st, err := os.Stat(file); err == nil && !st.IsDir() {
			if strings.HasPrefix(rel, "/assets/") {
				c.Set(fiber.HeaderCacheControl, "public, max-age=31536000, immutable")
			} else {
				c.Set(fiber.HeaderCacheControl, "no-cache")
			}
			return c.SendFile(file, true)
		}
		// A missing asset (has an extension) is a real 404, not the page.
		if strings.HasPrefix(rel, "/assets/") || (filepath.Ext(rel) != "" && filepath.Ext(rel) != ".html") {
			return fiber.ErrNotFound
		}
		c.Set(fiber.HeaderCacheControl, "no-cache")
		return c.SendFile(index, true)
	})
}

func securityHeaders(c *fiber.Ctx) {
	c.Set("X-Content-Type-Options", "nosniff")
	c.Set("X-Frame-Options", "DENY")
	c.Set("Referrer-Policy", "same-origin")
}
