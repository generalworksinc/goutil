package gw_web

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func newClientIPApp(t *testing.T, header string) *WebApp {
	t.Helper()
	app := NewAppWithSettings(func(c *WebCtx, err error) error { return err }, &AppSettings{ClientIPHeader: header})
	app.App.(*fiber.App).Get("/ip", func(c fiber.Ctx) error {
		return c.SendString((&WebCtx{Ctx: c}).IP())
	})
	return app
}

// 接続元が loopback(同じ機械の proxy)のときに要求を送り、ctx.IP() の値を返す
func ipFromLoopback(t *testing.T, app *WebApp, realIP string) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = app.App.(*fiber.App).Listener(listener, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() { _ = app.App.(*fiber.App).Shutdown() })
	req, err := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/ip", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if realIP != "" {
		req.Header.Set("X-Real-IP", realIP)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestClientIPHeaderFromLoopbackProxy(t *testing.T) {
	if got := ipFromLoopback(t, newClientIPApp(t, "X-Real-IP"), "203.0.113.7"); got != "203.0.113.7" {
		t.Fatalf("IP() = %q, want the header value from the loopback proxy", got)
	}
}

func TestClientIPHeaderFallsBackToPeerWhenHeaderIsMissingOrInvalid(t *testing.T) {
	for _, value := range []string{"", "not-an-ip"} {
		if got := ipFromLoopback(t, newClientIPApp(t, "X-Real-IP"), value); got != "127.0.0.1" {
			t.Fatalf("header %q: IP() = %q, want the peer 127.0.0.1", value, got)
		}
	}
}

func TestClientIPHeaderIgnoredFromNonLoopbackPeer(t *testing.T) {
	app := newClientIPApp(t, "X-Real-IP")
	req := httptest.NewRequest(http.MethodGet, "/ip", http.NoBody) // app.Test の接続元は 0.0.0.0(loopback ではない)
	req.Header.Set("X-Real-IP", "203.0.113.7")
	res, err := app.App.(*fiber.App).Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || string(body) != "0.0.0.0" {
		t.Fatalf("status %d, IP() = %q, want the non-loopback peer 0.0.0.0", res.StatusCode, body)
	}
}

func TestClientIPHeaderAcceptsIPv6FromLoopbackProxy(t *testing.T) {
	if got := ipFromLoopback(t, newClientIPApp(t, "X-Real-IP"), "2001:db8::7"); got != "2001:db8::7" {
		t.Fatalf("IP() = %q, want the IPv6 header value from the loopback proxy", got)
	}
}

func TestClientIPHeaderUnsetKeepsPeer(t *testing.T) {
	if got := ipFromLoopback(t, newClientIPApp(t, ""), "203.0.113.7"); got != "127.0.0.1" {
		t.Fatalf("IP() = %q, want the peer when ClientIPHeader is unset", got)
	}
}
