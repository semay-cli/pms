package api

import (
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/config"
)

func TestMountUI(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>app</html>"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "assets", "index-abc123.js"), []byte("console.log(1)"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "favicon.svg"), []byte("<svg/>"), 0o644)
	secret := filepath.Join(filepath.Dir(dir), "outside.txt")
	_ = os.WriteFile(secret, []byte("outside"), 0o644)
	t.Cleanup(func() { _ = os.Remove(secret) })

	s := &Server{Cfg: config.Config{UIDir: dir}, Log: zap.NewNop()}
	app := fiber.New(fiber.Config{ErrorHandler: errorHandler})
	app.Get("/api/v1/health", func(c *fiber.Ctx) error { return c.JSON(fiber.Map{"ok": true}) })
	s.mountUI(app)

	cases := []struct {
		method, path string
		status       int
		body, cache  string
	}{
		{"GET", "/", 200, "<html>app</html>", "no-cache"},
		{"GET", "/workflows/abc/v/1", 200, "<html>app</html>", "no-cache"},
		{"GET", "/auth/callback?code=x", 200, "<html>app</html>", "no-cache"},
		{"GET", "/assets/index-abc123.js", 200, "console.log(1)", "immutable"},
		{"GET", "/favicon.svg", 200, "<svg/>", "no-cache"},
		{"GET", "/assets/missing.js", 404, "", ""},
		{"GET", "/robots.txt", 404, "", ""},
		{"GET", "/../outside.txt", 404, "", ""},
		{"GET", "/assets/../../outside.txt", 404, "", ""},
		{"GET", "/api/v1/health", 200, `{"ok":true}`, ""},
		{"GET", "/api/v1/nope", 404, "", ""},
		{"POST", "/somewhere", 404, "", ""},
	}
	for _, tc := range cases {
		res, err := app.Test(httptest.NewRequest(tc.method, tc.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != tc.status {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, res.StatusCode, tc.status)
		}
		if tc.body != "" && string(b) != tc.body {
			t.Errorf("%s %s: body %q", tc.method, tc.path, b)
		}
		if strings.Contains(string(b), "outside") {
			t.Errorf("%s %s: served a file outside UI_DIR", tc.method, tc.path)
		}
		if tc.cache != "" && !strings.Contains(res.Header.Get("Cache-Control"), tc.cache) {
			t.Errorf("%s %s: cache-control %q", tc.method, tc.path, res.Header.Get("Cache-Control"))
		}
		if strings.HasPrefix(tc.path, "/api/v1/nope") && strings.Contains(string(b), "<html") {
			t.Errorf("unknown API path answered with the page")
		}
	}
}
