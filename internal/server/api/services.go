package api

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erikedits/homelydrive/internal/server/config"
	"github.com/erikedits/homelydrive/internal/server/core"
	"github.com/erikedits/homelydrive/internal/server/s3"
	"github.com/erikedits/homelydrive/internal/server/tailnet"
	"github.com/erikedits/homelydrive/internal/version"
)

// ----- Services port -----
//
// The services port (default 8421) is for backup tools, bots and containers
// on other devices. It only knows service keys: WebDAV under /dav/ and S3 on
// all other paths. The web interface and user logins are not reachable on
// it, so this is the port to publish through a Cloudflare tunnel.

// ServicesHandler returns the handler of the services port.
func (s *Server) ServicesHandler() http.Handler {
	s.S3 = &s3.Handler{
		C:   s.Core,
		Log: s.Log,
		Lookup: func(r *http.Request, accessKey string) (*core.ServiceKey, *core.Access, error) {
			return s.Core.ServiceAccess(accessKey)
		},
		Failed: func(r *http.Request) { s.signinFailed(clientIP(r)) },
		Used:   func(r *http.Request, k *core.ServiceKey) { s.Core.TouchServiceKey(k, clientIP(r)) },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.servicesAllowed(r.RemoteAddr) {
			http.Error(w, "Not reachable from this network", http.StatusForbidden)
			return
		}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.Log.Error("panic in service request", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		if s.fails.blocked(clientIP(r)) {
			w.Header().Set("Retry-After", "900")
			http.Error(w, "Too many failed sign-ins, try again later", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/dav" || strings.HasPrefix(r.URL.Path, "/dav/") {
			s.serveServiceDAV(w, r)
			return
		}
		s.S3.ServeHTTP(w, r)
	})
}

// serveServiceDAV serves WebDAV with the access key as user name and the
// secret as password.
func (s *Server) serveServiceDAV(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	if ok {
		k, a, err := s.Core.ServiceAccess(user)
		if err == nil && subtle.ConstantTimeCompare([]byte(pass), []byte(k.Secret)) == 1 {
			s.Core.TouchServiceKey(k, clientIP(r))
			switch r.Method {
			case "PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "LOCK":
				if !a.CanWrite {
					http.Error(w, "This access key may only read", http.StatusForbidden)
					return
				}
			}
			s.DAV.ServeAccess(w, r, a, -k.ID)
			return
		}
		s.signinFailed(clientIP(r))
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="Homelydrive Dienste", charset="UTF-8"`)
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

// servicesAllowed: this PC (and a Cloudflare tunnel running on it),
// Tailscale, and with ServicesLAN the home network.
func (s *Server) servicesAllowed(remoteAddr string) bool {
	conf := s.Cfg.Get()
	if tailnet.AllowRemote(remoteAddr, len(conf.ListenAddrs) > 0) {
		return true
	}
	if !conf.ServicesLAN {
		return false
	}
	ip, ok := addrOf(remoteAddr)
	return ok && (ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// ServicesListen returns the listen addresses of the services port: none
// (localhost and Tailscale) by default, all interfaces for the home network.
func ServicesListen(c config.Config) []string {
	port := strconv.Itoa(c.ServicesPort)
	if c.ServicesLAN {
		return []string{":" + port}
	}
	var out []string
	seen := map[string]bool{}
	for _, a := range c.ListenAddrs {
		host, _, err := net.SplitHostPort(a)
		if err != nil {
			continue
		}
		if addr := net.JoinHostPort(host, port); !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	return out
}

// clientIP is the address of the caller; behind a tunnel or proxy on this
// PC, the one it reports.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if tailnet.IsLoopback(r.RemoteAddr) {
		if v := strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip")); v != "" {
			return v
		}
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			first, _, _ := strings.Cut(v, ",")
			return strings.TrimSpace(first)
		}
	}
	return host
}

func addrOf(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(host)
	return ip.Unmap(), err == nil
}

func (s *Server) signinFailed(ip string) {
	if s.fails.fail(ip) {
		s.Log.Warn("too many failed sign-ins on the services port, blocking for 15 minutes", "ip", ip)
	}
}

// failLimiter blocks an address for 15 minutes after 10 failed sign-ins
// within 10 minutes, so access keys cannot be guessed.
type failLimiter struct {
	mu sync.Mutex
	m  map[string]*failEntry
}

type failEntry struct {
	count        int
	first, until time.Time
}

// fail records a failed sign-in and reports whether ip is now blocked.
func (l *failLimiter) fail(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.m == nil {
		l.m = map[string]*failEntry{}
	}
	if len(l.m) > 10000 {
		for k, e := range l.m {
			if now.Sub(e.first) > 10*time.Minute && now.After(e.until) {
				delete(l.m, k)
			}
		}
	}
	e := l.m[ip]
	if e == nil || now.Sub(e.first) > 10*time.Minute {
		e = &failEntry{first: now}
		l.m[ip] = e
	}
	e.count++
	if e.count == 10 {
		e.until = now.Add(15 * time.Minute)
		return true
	}
	return false
}

func (l *failLimiter) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.m[ip]
	return e != nil && time.Now().Before(e.until)
}

// ----- admin: service keys -----

func (s *Server) handleAdminServices(w http.ResponseWriter, r *http.Request, sess *core.Session) {
	keys, err := s.Core.ListServiceKeys()
	if err != nil {
		s.fail(w, err)
		return
	}
	conf := s.Cfg.Get()
	port := strconv.Itoa(conf.ServicesPort)
	ts := tailnet.GetStatus(r.Context())
	addrs := map[string][]string{"local": {"http://localhost:" + port}}
	if ts.DNSName != "" {
		addrs["tailscale"] = append(addrs["tailscale"], "http://"+ts.DNSName+":"+port)
	}
	for _, ip := range ts.IPs {
		if !strings.Contains(ip, ":") {
			addrs["tailscale"] = append(addrs["tailscale"], "http://"+ip+":"+port)
		}
	}
	for _, ip := range lanIPs() {
		addrs["lan"] = append(addrs["lan"], "http://"+ip+":"+port)
	}
	var space any
	if sp, err := s.Core.ServicesSpace(); err == nil {
		space = map[string]any{"id": sp.ID, "name": sp.Name}
	}
	ref := "main"
	if v := version.Version; v != "" && v[0] >= '0' && v[0] <= '9' {
		ref = "v" + v
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"keys":      keys,
		"port":      conf.ServicesPort,
		"lan":       conf.ServicesLAN,
		"off":       conf.ServicesOff,
		"addresses": addrs,
		"space":     space,
		"docs":      "https://github.com/" + version.Repo + "/blob/" + ref + "/docs/dienste.md",
	})
}

func (s *Server) handleAdminCreateService(w http.ResponseWriter, r *http.Request, sess *core.Session) {
	var req struct {
		Name     string `json:"name"`
		CanWrite bool   `json:"can_write"`
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	k, err := s.Core.CreateServiceKey(req.Name, req.CanWrite)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.notifyRootsChanged()
	writeJSON(w, http.StatusOK, k)
}

func (s *Server) handleAdminUpdateService(w http.ResponseWriter, r *http.Request, sess *core.Session) {
	var req struct {
		CanWrite bool `json:"can_write"`
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	k, err := s.Core.UpdateServiceKey(pathID(r), req.CanWrite)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (s *Server) handleAdminRenewService(w http.ResponseWriter, r *http.Request, sess *core.Session) {
	k, err := s.Core.RenewServiceSecret(pathID(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (s *Server) handleAdminDeleteService(w http.ResponseWriter, r *http.Request, sess *core.Session) {
	if err := s.Core.DeleteServiceKey(pathID(r)); err != nil {
		s.fail(w, err)
		return
	}
	ok(w)
}

func (s *Server) handleAdminServiceSettings(w http.ResponseWriter, r *http.Request, sess *core.Session) {
	var req struct {
		Port *int  `json:"port"`
		LAN  *bool `json:"lan"`
		Off  *bool `json:"off"`
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.Port != nil && (*req.Port < 1 || *req.Port > 65535 || *req.Port == s.Cfg.Get().Port) {
		s.fail(w, &core.BadRequest{Msg: "Ungültiger Port."})
		return
	}
	err := s.Cfg.Update(func(c *config.Config) {
		if req.Port != nil {
			c.ServicesPort = *req.Port
		}
		if req.LAN != nil {
			c.ServicesLAN = *req.LAN
		}
		if req.Off != nil {
			c.ServicesOff = *req.Off
		}
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	after := s.Cfg.Get()
	if s.Services != nil {
		go s.Services.Reconfigure(after.ServicesPort, ServicesListen(after), after.ServicesOff)
	}
	s.handleAdminServices(w, r, sess)
}

// lanIPs lists this PC's IPv4 addresses in the home network.
func lanIPs() []string {
	var out []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			pfx, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			ip := pfx.Addr()
			if ip.Is4() && ip.IsPrivate() && !tailnet.IsTailscaleAddr(ip) {
				out = append(out, ip.String())
			}
		}
	}
	sort.Strings(out)
	return out
}
