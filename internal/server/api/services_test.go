package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/erikedits/homelydrive/internal/server/core"
)

// servicesEnv starts the services port of an environment.
func servicesEnv(t *testing.T) (*env, *httptest.Server) {
	t.Helper()
	e := newEnv(t, 1)
	e.user("admin", true)
	srv := httptest.NewServer(e.api.ServicesHandler())
	t.Cleanup(srv.Close)
	return e, srv
}

func davDo(t *testing.T, srv *httptest.Server, k *core.ServiceKey, secret, method, p string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+p, bytes.NewReader(body))
	if k != nil {
		req.SetBasicAuth(k.AccessKey, secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestServiceWebDAV(t *testing.T) {
	e, srv := servicesEnv(t)
	bot, err := e.core.CreateServiceKey("Discord-Bot", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(bot.AccessKey) != 20 || len(bot.Secret) != 40 {
		t.Fatalf("key %+v", bot)
	}

	// A bot uploads a backup with one plain HTTP request.
	if code, body := davDo(t, srv, bot, bot.Secret, "MKCOL", "/dav/backups", nil); code != http.StatusCreated {
		t.Fatalf("mkcol %d %s", code, body)
	}
	if code, body := davDo(t, srv, bot, bot.Secret, "PUT", "/dav/backups/server-2026.zip", []byte("backup data")); code != http.StatusCreated {
		t.Fatalf("put %d %s", code, body)
	}
	if code, body := davDo(t, srv, bot, bot.Secret, "GET", "/dav/backups/server-2026.zip", nil); code != 200 || string(body) != "backup data" {
		t.Fatalf("get %d %q", code, body)
	}
	// It lands in the shared drive "Dienste", in the bot's folder, where admins see it.
	space, err := e.core.ServicesSpace()
	if err != nil || space.Name != "Dienste" {
		t.Fatalf("space %v %v", space, err)
	}
	admin, _ := e.core.GetUserByName("admin")
	a, err := e.core.ResolveAccess(admin, "team:"+itoa(int(space.ID)))
	if err != nil {
		t.Fatalf("admin cannot open Dienste: %v", err)
	}
	if fi, err := e.core.Stat(a, "Discord-Bot/backups/server-2026.zip"); err != nil || fi.Size != 11 {
		t.Fatalf("stat %+v %v", fi, err)
	}

	// The key only reaches its own folder.
	other, _ := e.core.CreateServiceKey("Jellyfin", false)
	if code, _ := davDo(t, srv, other, other.Secret, "GET", "/dav/../Discord-Bot/backups/server-2026.zip", nil); code != http.StatusNotFound {
		t.Fatalf("escaped to another folder: %d", code)
	}
	// Read-only keys cannot write.
	if code, _ := davDo(t, srv, other, other.Secret, "PUT", "/dav/x.txt", []byte("x")); code != http.StatusForbidden && code != http.StatusMethodNotAllowed {
		t.Fatalf("read-only put: %d", code)
	}
	// User logins do not work on the services port, the web interface is not there.
	if code, _ := davDo(t, srv, nil, "", "GET", "/dav/", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", code)
	}
	if code, _ := davDo(t, srv, nil, "", "GET", "/api/v1/ping", nil); code != http.StatusForbidden {
		t.Fatalf("web api on services port: %d", code)
	}

	// A new secret replaces the old one at once.
	renewed, _ := e.core.RenewServiceSecret(bot.ID)
	if code, _ := davDo(t, srv, bot, bot.Secret, "GET", "/dav/", nil); code != http.StatusUnauthorized {
		t.Fatalf("old secret still works: %d", code)
	}
	if code, _ := davDo(t, srv, bot, renewed.Secret, "PROPFIND", "/dav/", nil); code != http.StatusMultiStatus {
		t.Fatalf("new secret: %d", code)
	}

	// Guessing is stopped after 10 wrong secrets.
	for i := 0; i < 10; i++ {
		davDo(t, srv, bot, "falsch", "GET", "/dav/", nil)
	}
	if code, _ := davDo(t, srv, bot, renewed.Secret, "GET", "/dav/", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("not blocked: %d", code)
	}

	// Deleting the key keeps the files.
	if err := e.core.DeleteServiceKey(bot.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.core.Stat(a, "Discord-Bot/backups/server-2026.zip"); err != nil {
		t.Fatalf("files gone with the key: %v", err)
	}
}

func TestServicesListen(t *testing.T) {
	e := newEnv(t, 1)
	c := e.api.Cfg.Get()
	if got := ServicesListen(c); len(got) != 0 {
		t.Fatalf("default: %v", got)
	}
	c.ServicesLAN = true
	if got := ServicesListen(c); strings.Join(got, ",") != ":8421" {
		t.Fatalf("lan: %v", got)
	}
	c.ServicesLAN = false
	c.ListenAddrs = []string{"0.0.0.0:8420"}
	if got := ServicesListen(c); strings.Join(got, ",") != "0.0.0.0:8421" {
		t.Fatalf("docker: %v", got)
	}
}
