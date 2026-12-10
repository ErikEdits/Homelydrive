package main

// Setting up and managing the server in a terminal, for servers without a
// screen (a Debian VPS, a Raspberry Pi). Everything the server window does
// can be done here too.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/kardianos/service"
	"golang.org/x/term"

	"github.com/erikedits/homelydrive/internal/server/config"
	"github.com/erikedits/homelydrive/internal/server/core"
	"github.com/erikedits/homelydrive/internal/server/tailnet"
	"github.com/erikedits/homelydrive/internal/version"
)

const serviceDataDir = "/var/lib/homelydrive"

// stdin is shared, so that answers piped in line by line all arrive.
var stdin = bufio.NewReader(os.Stdin)

func ask(prompt, def string) string {
	if def != "" {
		fmt.Fprintf(os.Stderr, "%s [%s]: ", prompt, def)
	} else {
		fmt.Fprintf(os.Stderr, "%s: ", prompt)
	}
	line, _ := stdin.ReadString('\n')
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}

func askYes(prompt string, def bool) bool {
	hint := "j/N"
	if def {
		hint = "J/n"
	}
	switch strings.ToLower(ask(prompt+" ("+hint+")", "")) {
	case "":
		return def
	case "j", "ja", "y", "yes":
		return true
	}
	return false
}

// readPassword reads a password without showing it (from HOMELYDRIVE_PASSWORD
// if set, e.g. in scripts).
func readPassword(prompt string) string {
	if pw := os.Getenv("HOMELYDRIVE_PASSWORD"); pw != "" {
		return pw
	}
	fmt.Fprint(os.Stderr, prompt)
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err == nil {
			return string(b)
		}
	}
	line, _ := stdin.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

// checkDataDir stops management commands from quietly using an empty data
// folder of the current user while the installed service keeps its data in
// /var/lib/homelydrive, which only root may read.
func checkDataDir(explicit bool) error {
	if explicit || runtime.GOOS != "linux" || os.Geteuid() == 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(serviceDataDir, "config.json")); err == nil || errors.Is(err, os.ErrPermission) {
		return errors.New("die Daten des Servers gehören root, bitte mit sudo ausführen: sudo homelydrive-server " + strings.Join(os.Args[1:], " "))
	}
	return nil
}

// restartService restarts the installed service, so that it picks up
// changed settings and reads new folders right away.
func restartService(dataDir string) {
	if svc, err := service.New(&program{dataDir: dataDir}, serviceConfig(dataDir)); err == nil {
		if st, err := svc.Status(); err == nil && st == service.StatusRunning {
			if err := svc.Restart(); err == nil {
				fmt.Println("Server neu gestartet, die Änderung gilt jetzt.")
				return
			}
		}
	}
	if cfg, err := config.Load(dataDir); err == nil && ping(cfg.Get().Port) {
		fmt.Println("Bitte den Server neu starten, damit die Änderung gilt.")
	}
}

// ----- status -----

func statusCmd(dataDir string) error {
	c, closeFn, err := openCore(dataDir)
	if err != nil {
		return err
	}
	defer closeFn()
	cfg := c.Cfg.Get()
	fmt.Printf("Homelydrive Server %s\n\n", version.Version)
	running := "läuft nicht"
	if ping(cfg.Port) {
		running = "läuft"
	}
	if svc, err := service.New(&program{dataDir: dataDir}, serviceConfig(dataDir)); err == nil {
		if st, err := svc.Status(); err == nil && st == service.StatusRunning {
			running = "läuft (als Dienst)"
		}
	}
	fmt.Printf("Server:          %s, Port %d\n", running, cfg.Port)
	fmt.Printf("Datenordner:     %s\n", dataDir)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ts := tailnet.GetStatus(ctx)
	switch {
	case ts.Running:
		name := ts.DNSName
		if name == "" {
			name = strings.Join(ts.IPs, ", ")
		}
		fmt.Printf("Tailscale:       verbunden als %s\n", name)
		fmt.Println("Adressen für Apps und Browser:")
		scheme := "http"
		if cfg.HTTPS {
			scheme = "https"
		}
		if ts.DNSName != "" {
			fmt.Printf("  %s://%s:%d\n", scheme, ts.DNSName, cfg.Port)
		}
		for _, ip := range ts.IPs {
			if !strings.Contains(ip, ":") {
				fmt.Printf("  http://%s:%d\n", ip, cfg.Port)
			}
		}
	case ts.Installed:
		fmt.Println("Tailscale:       installiert, aber nicht verbunden. Verbinden mit: sudo tailscale up")
	default:
		fmt.Println("Tailscale:       fehlt. Einrichten mit: sudo homelydrive-server setup")
	}

	fmt.Println("\nSpeicherorte:")
	for _, l := range c.Locations() {
		if l.Error != "" {
			fmt.Printf("  %s  (%s)\n", l.Path, l.Error)
			continue
		}
		fmt.Printf("  %s  %s frei von %s\n", l.Path, human(l.Free), human(l.Total))
	}

	users, _ := c.ListUsers()
	var admins []string
	for _, u := range users {
		if u.IsAdmin {
			admins = append(admins, u.Username)
		}
	}
	fmt.Printf("\nBenutzer:        %d (Admins: %s)\n", len(users), strings.Join(admins, ", "))
	for _, kind := range []string{core.KindTeam, core.KindMount} {
		list, _ := c.ListSharedSpaces(kind)
		var names []string
		for _, s := range list {
			n := s.Name
			if s.RootPath != "" {
				n += " → " + s.RootPath
			}
			names = append(names, n)
		}
		label := "Geteilte Ablagen:"
		if kind == core.KindMount {
			label = "Eingebundene Ordner:"
		}
		if len(names) == 0 {
			names = []string{"keine"}
		}
		fmt.Printf("%-16s %s\n", label, strings.Join(names, ", "))
	}
	keys, _ := c.ListServiceKeys()
	svcState := fmt.Sprintf("Port %d, auf diesem Server und über Tailscale", cfg.ServicesPort)
	if cfg.ServicesLAN {
		svcState += " und im Heimnetz"
	}
	if cfg.ServicesOff {
		svcState = "ausgeschaltet"
	}
	fmt.Printf("Dienste:         %s, %d Zugänge\n", svcState, len(keys))

	fmt.Println("\nServer-Fenster vom eigenen PC aus (SSH-Tunnel):")
	fmt.Printf("  ssh -L %d:127.0.0.1:%d BENUTZER@SERVER   dann im Browser: http://localhost:%d/admin/\n", cfg.Port, cfg.Port, cfg.Port)
	return nil
}

func human(n uint64) string {
	switch {
	case n >= 1<<40:
		return fmt.Sprintf("%.1f TB", float64(n)/(1<<40))
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	default:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
}

// ----- storage locations -----

func storageCmd(dataDir string, args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	c, closeFn, err := openCore(dataDir)
	if err != nil {
		return err
	}
	defer closeFn()
	switch {
	case args[0] == "list":
		for _, l := range c.Locations() {
			fmt.Printf("%s  %s frei von %s\n", l.Path, human(l.Free), human(l.Total))
		}
		return nil
	case args[0] == "add" && len(args) == 2:
		if err := c.AddLocation(args[1]); err != nil {
			return err
		}
		fmt.Printf("Speicherort %s hinzugefügt. Neue Dateien landen dort, wo am meisten Platz frei ist.\n", args[1])
	case args[0] == "remove" && len(args) == 2:
		if err := c.RemoveLocation(args[1]); err != nil {
			return err
		}
		fmt.Printf("Speicherort %s entfernt.\n", args[1])
	default:
		return errors.New("usage: homelydrive-server storage list | add PFAD | remove PFAD")
	}
	restartService(dataDir)
	return nil
}

// ----- shared drives and mounted folders -----

// memberFlags reads --user NAME[:ro] (repeatable), --read-only and --nobody.
type memberFlags struct {
	users    []string
	readOnly bool
	nobody   bool
}

func (m *memberFlags) register(fs *flag.FlagSet) {
	fs.Func("user", "Benutzer mit Zugriff, NAME oder NAME:ro für nur lesen (mehrfach möglich)", func(v string) error {
		m.users = append(m.users, v)
		return nil
	})
	fs.BoolVar(&m.readOnly, "read-only", false, "alle Benutzer dürfen nur lesen")
	fs.BoolVar(&m.nobody, "nobody", false, "noch niemandem Zugriff geben")
}

// members turns the flags into members; without --user all users get access.
func (m *memberFlags) members(c *core.Core) ([]core.Member, error) {
	var out []core.Member
	if m.nobody {
		return out, nil
	}
	if len(m.users) == 0 {
		users, err := c.ListUsers()
		if err != nil {
			return nil, err
		}
		for _, u := range users {
			out = append(out, core.Member{UserID: u.ID, Username: u.Username, CanWrite: !m.readOnly})
		}
		return out, nil
	}
	for _, v := range m.users {
		name, mode, _ := strings.Cut(v, ":")
		u, err := c.GetUserByName(name)
		if err != nil {
			return nil, fmt.Errorf("Benutzer %q gibt es nicht", name)
		}
		out = append(out, core.Member{UserID: u.ID, Username: u.Username, CanWrite: mode != "ro" && !m.readOnly})
	}
	return out, nil
}

func describeMembers(ms []core.Member) string {
	if len(ms) == 0 {
		return "noch niemand"
	}
	var parts []string
	for _, m := range ms {
		mode := "lesen und schreiben"
		if !m.CanWrite {
			mode = "nur lesen"
		}
		parts = append(parts, m.Username+" ("+mode+")")
	}
	return strings.Join(parts, ", ")
}

func spaceCmd(dataDir, kind string, args []string) error {
	cmd := "team"
	if kind == core.KindMount {
		cmd = "mount"
	}
	usage := fmt.Errorf("usage: homelydrive-server %s list | add NAME [PFAD] [--user NAME[:ro]]... [--read-only] | members NAME --user ... | delete NAME", cmd)
	if len(args) == 0 {
		args = []string{"list"}
	}
	c, closeFn, err := openCore(dataDir)
	if err != nil {
		return err
	}
	defer closeFn()
	list, err := c.ListSharedSpaces(kind)
	if err != nil {
		return err
	}
	find := func(name string) (*core.SharedSpace, error) {
		for i := range list {
			if strings.EqualFold(list[i].Name, name) {
				return &list[i], nil
			}
		}
		return nil, fmt.Errorf("%q gibt es nicht", name)
	}
	switch args[0] {
	case "list":
		if len(list) == 0 {
			fmt.Println("Noch keine vorhanden.")
		}
		for _, s := range list {
			if s.RootPath != "" {
				fmt.Printf("%s → %s\n  Zugriff: %s\n", s.Name, s.RootPath, describeMembers(s.Members))
			} else {
				fmt.Printf("%s\n  Zugriff: %s\n", s.Name, describeMembers(s.Members))
			}
		}
		return nil
	case "add":
		fs := flag.NewFlagSet(cmd+" add", flag.ContinueOnError)
		var mf memberFlags
		mf.register(fs)
		pos, err := parseMixed(fs, args[1:])
		if err != nil {
			return err
		}
		want := 1
		if kind == core.KindMount {
			want = 2
		}
		if len(pos) != want {
			return usage
		}
		members, err := mf.members(c)
		if err != nil {
			return err
		}
		root := ""
		if kind == core.KindMount {
			if root, err = filepath.Abs(pos[1]); err != nil {
				return err
			}
		}
		if _, err := c.CreateSharedSpace(kind, pos[0], root, members); err != nil {
			return err
		}
		fmt.Printf("%q angelegt. Zugriff: %s\n", pos[0], describeMembers(members))
	case "members":
		fs := flag.NewFlagSet(cmd+" members", flag.ContinueOnError)
		var mf memberFlags
		mf.register(fs)
		pos, err := parseMixed(fs, args[1:])
		if err != nil || len(pos) != 1 {
			return usage
		}
		s, err := find(pos[0])
		if err != nil {
			return err
		}
		members, err := mf.members(c)
		if err != nil {
			return err
		}
		if err := c.SetMembers(s.ID, members); err != nil {
			return err
		}
		fmt.Printf("Zugriff auf %q: %s\n", s.Name, describeMembers(members))
	case "delete":
		fs := flag.NewFlagSet(cmd+" delete", flag.ContinueOnError)
		files := fs.Bool("files", false, "auch die Dateien löschen (nur geteilte Ablagen)")
		pos, err := parseMixed(fs, args[1:])
		if err != nil || len(pos) != 1 {
			return usage
		}
		s, err := find(pos[0])
		if err != nil {
			return err
		}
		if err := c.DeleteSharedSpace(s.ID, *files && kind == core.KindTeam); err != nil {
			return err
		}
		if kind == core.KindMount {
			fmt.Printf("%q ist nicht mehr eingebunden, der Ordner %s bleibt unverändert.\n", s.Name, s.RootPath)
		} else {
			fmt.Printf("%q gelöscht.\n", s.Name)
		}
	default:
		return usage
	}
	restartService(dataDir)
	return nil
}

// parseMixed parses flags that may come before or after the positional
// arguments ("add Anime /mnt/anime --read-only").
func parseMixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// ----- service keys -----

func keyCmd(dataDir string, args []string) error {
	usage := errors.New("usage: homelydrive-server key list | add NAME [--read-only] | show NAME | renew NAME | delete NAME")
	if len(args) == 0 {
		args = []string{"list"}
	}
	c, closeFn, err := openCore(dataDir)
	if err != nil {
		return err
	}
	defer closeFn()
	find := func(name string) (*core.ServiceKey, error) {
		keys, err := c.ListServiceKeys()
		if err != nil {
			return nil, err
		}
		for i := range keys {
			if strings.EqualFold(keys[i].Name, name) {
				return &keys[i], nil
			}
		}
		return nil, fmt.Errorf("einen Zugang %q gibt es nicht", name)
	}
	switch args[0] {
	case "list":
		keys, err := c.ListServiceKeys()
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			fmt.Println("Noch keine Dienst-Zugänge. Anlegen mit: homelydrive-server key add NAME")
		}
		for _, k := range keys {
			mode := "lesen und schreiben"
			if !k.CanWrite {
				mode = "nur lesen"
			}
			used := "noch nie benutzt"
			if k.LastUsedAt > 0 {
				used = "zuletzt " + time.UnixMilli(k.LastUsedAt).Format("02.01.2006 15:04") + " von " + k.LastIP
			}
			fmt.Printf("%-20s %s  Dienste/%s  %s, %s\n", k.Name, k.AccessKey, k.Folder, mode, used)
		}
		return nil
	case "add":
		fs := flag.NewFlagSet("key add", flag.ContinueOnError)
		readOnly := fs.Bool("read-only", false, "der Dienst darf nur lesen")
		pos, err := parseMixed(fs, args[1:])
		if err != nil || len(pos) != 1 {
			return usage
		}
		k, err := c.CreateServiceKey(pos[0], !*readOnly)
		if err != nil {
			return err
		}
		printKey(c, k)
	case "show", "renew":
		if len(args) != 2 {
			return usage
		}
		k, err := find(args[1])
		if err != nil {
			return err
		}
		if args[0] == "renew" {
			if k, err = c.RenewServiceSecret(k.ID); err != nil {
				return err
			}
			fmt.Println("Neues Geheimnis erzeugt, das alte gilt nicht mehr.")
		}
		printKey(c, k)
	case "delete":
		if len(args) != 2 {
			return usage
		}
		k, err := find(args[1])
		if err != nil {
			return err
		}
		if err := c.DeleteServiceKey(k.ID); err != nil {
			return err
		}
		fmt.Printf("Zugang %q gelöscht, der Ordner Dienste/%s bleibt erhalten.\n", k.Name, k.Folder)
	default:
		return usage
	}
	return nil
}

func printKey(c *core.Core, k *core.ServiceKey) {
	cfg := c.Cfg.Get()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host := "SERVER"
	if ts := tailnet.GetStatus(ctx); ts.DNSName != "" {
		host = ts.DNSName
	}
	base := fmt.Sprintf("http://%s:%d", host, cfg.ServicesPort)
	mode := "lesen und schreiben"
	if !k.CanWrite {
		mode = "nur lesen"
	}
	fmt.Printf(`Dienst:            %s (%s)
Ordner:            Dienste/%s
Zugangsschlüssel:  %s
Geheimnis:         %s

S3:     Endpunkt %s, Region us-east-1, Pfad-Stil einschalten
WebDAV: %s/dav/  (Benutzername = Zugangsschlüssel, Passwort = Geheimnis)
Test:   curl -T datei.txt -u %s:%s %s/dav/datei.txt

Über den Cloudflare-Tunnel statt %s die eigene Adresse nehmen.
Anleitung: https://github.com/%s/blob/main/docs/dienste.md
`, k.Name, mode, k.Folder, k.AccessKey, k.Secret, base, base, k.AccessKey, k.Secret, base, base, version.Repo)
}

// ----- settings -----

func configCmd(dataDir string, args []string) error {
	usage := errors.New("usage: homelydrive-server config list | get NAME | set NAME WERT")
	if len(args) == 0 {
		args = []string{"list"}
	}
	cfg, err := config.Load(dataDir)
	if err != nil {
		return err
	}
	current := map[string]any{}
	b, _ := json.Marshal(cfg.Get())
	json.Unmarshal(b, &current)
	switch {
	case args[0] == "list":
		names := make([]string, 0, len(current))
		for k := range current {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			v, _ := json.Marshal(current[k])
			fmt.Printf("%-24s %s\n", k, v)
		}
		return nil
	case args[0] == "get" && len(args) == 2:
		v, ok := current[args[1]]
		if !ok {
			return fmt.Errorf("unbekannte Einstellung %q (alle zeigt: homelydrive-server config list)", args[1])
		}
		out, _ := json.Marshal(v)
		fmt.Println(string(out))
		return nil
	case args[0] == "set" && len(args) == 3:
		known := map[string]bool{"services_off": true, "services_lan": true, "listen_addrs": true}
		if _, ok := current[args[1]]; !ok && !known[args[1]] {
			return fmt.Errorf("unbekannte Einstellung %q (alle zeigt: homelydrive-server config list)", args[1])
		}
		var v any
		if err := json.Unmarshal([]byte(args[2]), &v); err != nil {
			v = args[2] // plain text such as "en"
		}
		if s, ok := v.(string); ok && args[1] == "listen_addrs" {
			v = strings.Split(s, ",")
		}
		var bad error
		err := cfg.Update(func(c *config.Config) {
			m := map[string]any{}
			b, _ := json.Marshal(c)
			json.Unmarshal(b, &m)
			m[args[1]] = v
			b, _ = json.Marshal(m)
			var next config.Config
			if bad = json.Unmarshal(b, &next); bad == nil {
				*c = next
			}
		})
		if bad != nil {
			return fmt.Errorf("ungültiger Wert für %s", args[1])
		}
		if err != nil {
			return err
		}
		fmt.Printf("%s = %s\n", args[1], args[2])
		restartService(dataDir)
		return nil
	}
	return usage
}

// ----- guided setup -----

func setupCmd(dataDir string) error {
	fmt.Println("Homelydrive einrichten. Enter übernimmt den Vorschlag in Klammern.")
	fmt.Println()

	// 1. Tailscale
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	ts := tailnet.GetStatus(ctx)
	cancel()
	switch {
	case ts.Running:
		fmt.Printf("✓ Tailscale ist verbunden (%s).\n", firstNonEmpty(ts.DNSName, strings.Join(ts.IPs, ", ")))
	case runtime.GOOS != "linux":
		fmt.Println("! Tailscale ist nicht verbunden. Bitte installieren und anmelden: https://tailscale.com/download")
	default:
		if !ts.Installed && askYes("Tailscale fehlt. Jetzt installieren (von tailscale.com)?", true) {
			if err := runCmd("sh", "-c", "curl -fsSL https://tailscale.com/install.sh | sh"); err != nil {
				fmt.Println("! Tailscale konnte nicht installiert werden:", err)
			}
		}
		if tailnet.CLIPath() != "" && askYes("Diesen Server jetzt bei Tailscale anmelden (tailscale up)?", true) {
			fmt.Println("Den angezeigten Link im Browser öffnen und mit deinem Tailscale-Konto anmelden.")
			if err := runCmd(tailnet.CLIPath(), "up"); err != nil {
				fmt.Println("! tailscale up:", err)
			}
		}
	}
	fmt.Println()

	c, closeFn, err := openCore(dataDir)
	if err != nil {
		return err
	}
	restart := false

	// 2. Administrator
	users, _ := c.ListUsers()
	if len(users) == 0 {
		fmt.Println("Zuerst ein Admin-Konto. Damit meldest du dich in den Apps und im Server-Fenster an.")
		for {
			name := ask("Benutzername", "admin")
			pw := readPassword("Passwort (mind. 6 Zeichen): ")
			if pw2 := readPassword("Passwort wiederholen: "); pw2 != pw {
				fmt.Println("! Die Passwörter sind verschieden, bitte nochmal.")
				continue
			}
			u, err := c.CreateUser(core.NewUser{Username: name, Password: pw, IsAdmin: true})
			if err != nil {
				fmt.Println("!", err)
				continue
			}
			fmt.Printf("✓ Admin %s angelegt.\n", u.Username)
			break
		}
	} else {
		var names []string
		for _, u := range users {
			names = append(names, u.Username)
		}
		fmt.Printf("✓ Benutzer: %s\n", strings.Join(names, ", "))
	}
	for askYes("Einen (weiteren) Benutzer anlegen?", false) {
		name := ask("Benutzername", "")
		if name == "" {
			continue
		}
		pw := readPassword("Passwort: ")
		admin := askYes("Admin?", false)
		if u, err := c.CreateUser(core.NewUser{Username: name, Password: pw, IsAdmin: admin}); err != nil {
			fmt.Println("!", err)
		} else {
			fmt.Printf("✓ Benutzer %s angelegt.\n", u.Username)
		}
	}
	fmt.Println()

	// 3. Where the files go
	locs := c.Cfg.Get().StorageLocations
	fmt.Println("Speicherort: der Ordner (die Festplatte), in dem Homelydrive die Dateien der Benutzer ablegt.")
	where := ask("Speicherort", locs[0])
	if p := filepath.Clean(where); p != filepath.Clean(locs[0]) {
		if !filepath.IsAbs(p) {
			fmt.Println("! Bitte einen vollständigen Pfad wie /mnt/daten/homelydrive angeben, Speicherort bleibt", locs[0])
		} else if len(locs) == 1 && !hasUserFiles(locs[0]) {
			// Nothing stored yet: move the default instead of adding a second place.
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			if err := c.Cfg.Update(func(cfg *config.Config) { cfg.StorageLocations = []string{p} }); err != nil {
				return err
			}
			fmt.Printf("✓ Dateien liegen jetzt in %s.\n", p)
			restart = true
		} else if err := c.AddLocation(p); err != nil {
			fmt.Println("!", err)
		} else {
			fmt.Printf("✓ Speicherort %s hinzugefügt.\n", p)
			restart = true
		}
	}
	fmt.Println()

	// 4. Existing folders, e.g. a disk with films
	fmt.Println("Vorhandene Ordner einbinden: z. B. eine Festplatte mit Filmen (/mnt/anime). Die Dateien bleiben, wo sie sind.")
	for {
		p := ask("Ordner einbinden (Enter = fertig)", "")
		if p == "" {
			break
		}
		abs, _ := filepath.Abs(p)
		name := ask("Name in Homelydrive", filepath.Base(abs))
		readOnly := askYes("Nur lesen (die Apps können nichts ändern oder löschen)?", false)
		mf := memberFlags{readOnly: readOnly}
		members, err := mf.members(c)
		if err == nil {
			_, err = c.CreateSharedSpace(core.KindMount, name, abs, members)
		}
		if err != nil {
			fmt.Println("!", err)
			continue
		}
		fmt.Printf("✓ %s eingebunden als %q für %s.\n", abs, name, describeMembers(members))
		restart = true
	}
	fmt.Println()

	// 5. Start the service (it reads the new folders when it starts).
	if svc, err := service.New(&program{dataDir: dataDir}, serviceConfig(dataDir)); err == nil {
		if st, err := svc.Status(); err == nil {
			if st != service.StatusRunning {
				if err := svc.Start(); err == nil {
					fmt.Println("✓ Server gestartet.")
				}
			} else if restart {
				svc.Restart()
				fmt.Println("✓ Server neu gestartet.")
			}
		}
	}
	fmt.Println("\nFertig! Weitere Befehle: homelydrive-server help")
	fmt.Println("Dienste (Backups, Bots, Container) anbinden: homelydrive-server key add NAME")
	fmt.Println()
	closeFn()
	return statusCmd(dataDir)
}

func hasUserFiles(loc string) bool {
	for _, sub := range []string{"users", "teams"} {
		entries, err := os.ReadDir(filepath.Join(loc, sub))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if inner, err := os.ReadDir(filepath.Join(loc, sub, e.Name())); err == nil && len(inner) > 0 {
				return true
			}
		}
	}
	return false
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// headless reports a Linux machine without a screen for the server window.
func headless() bool {
	return runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
}

func printHeadlessHelp(dataDir string) {
	port := config.DefaultPort
	if cfg, err := config.Load(dataDir); err == nil {
		port = cfg.Get().Port
	}
	fmt.Printf(`Dieser Server hat keinen Bildschirm für das Server-Fenster.

Einrichten im Terminal:   sudo homelydrive-server setup
Zustand und Adressen:     sudo homelydrive-server status
Alle Befehle:             homelydrive-server help

Das Server-Fenster lässt sich auch vom eigenen PC aus öffnen (SSH-Tunnel):
  ssh -L %d:127.0.0.1:%d BENUTZER@SERVER
und dann im Browser: http://localhost:%d/admin/
`, port, port, port)
}
