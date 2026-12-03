package core

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"strconv"
	"strings"

	"github.com/erikedits/homelydrive/internal/server/fsname"
)

// ----- Access keys for outside services -----
//
// Backup tools, bots and containers on other devices use one folder of the
// shared drive "Dienste" with an access key, over WebDAV or S3 on the
// services port. Admins see these folders like any shared drive.

const servicesSpaceName = "Dienste"

// ServiceKey lets one outside service use its folder.
type ServiceKey struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	AccessKey  string `json:"access_key"`
	Secret     string `json:"secret"`
	Folder     string `json:"folder"`
	CanWrite   bool   `json:"can_write"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
	LastIP     string `json:"last_ip"`
}

const serviceKeyCols = `id, name, access_key, secret, folder, can_write, created_at, last_used_at, last_ip`

func scanServiceKey(row interface{ Scan(...any) error }) (*ServiceKey, error) {
	k := &ServiceKey{}
	err := row.Scan(&k.ID, &k.Name, &k.AccessKey, &k.Secret, &k.Folder, &k.CanWrite, &k.CreatedAt, &k.LastUsedAt, &k.LastIP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return k, err
}

// ListServiceKeys returns all service keys.
func (c *Core) ListServiceKeys() ([]ServiceKey, error) {
	rows, err := c.DB.Query(`SELECT ` + serviceKeyCols + ` FROM service_keys ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServiceKey{}
	for rows.Next() {
		k, err := scanServiceKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

// GetServiceKey loads a service key.
func (c *Core) GetServiceKey(id int64) (*ServiceKey, error) {
	return scanServiceKey(c.DB.QueryRow(`SELECT `+serviceKeyCols+` FROM service_keys WHERE id = ?`, id))
}

// CreateServiceKey makes a key for a new service, with its own folder.
func (c *Core) CreateServiceKey(name string, canWrite bool) (*ServiceKey, error) {
	name = strings.TrimSpace(name)
	if !fsname.ValidName(name) || len(name) > 64 {
		return nil, badRequest("Ungültiger Name.")
	}
	s, err := c.ServicesSpace()
	if err != nil {
		return nil, err
	}
	folder := fsname.Sanitize(name)
	if err := c.ensureServiceFolder(s, folder); err != nil {
		return nil, err
	}
	res, err := c.DB.Exec(`INSERT INTO service_keys(name, access_key, secret, folder, can_write, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		name, newAccessKey(), newSecret(), folder, canWrite, now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	c.Log.Info("service key created", "name", name, "write", canWrite)
	return c.GetServiceKey(id)
}

// UpdateServiceKey changes whether a service may write.
func (c *Core) UpdateServiceKey(id int64, canWrite bool) (*ServiceKey, error) {
	res, err := c.DB.Exec(`UPDATE service_keys SET can_write = ? WHERE id = ?`, canWrite, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return c.GetServiceKey(id)
}

// RenewServiceSecret replaces the secret; the old one stops working at once.
func (c *Core) RenewServiceSecret(id int64) (*ServiceKey, error) {
	res, err := c.DB.Exec(`UPDATE service_keys SET secret = ? WHERE id = ?`, newSecret(), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return c.GetServiceKey(id)
}

// DeleteServiceKey removes a key. The service's folder and files stay.
func (c *Core) DeleteServiceKey(id int64) error {
	k, err := c.GetServiceKey(id)
	if err != nil {
		return err
	}
	// Unfinished S3 uploads of the key leave their parts on disk.
	if rows, err := c.DB.Query(`SELECT dir FROM s3_uploads WHERE key_id = ?`, id); err == nil {
		var dirs []string
		for rows.Next() {
			var d string
			rows.Scan(&d)
			dirs = append(dirs, d)
		}
		rows.Close()
		for _, d := range dirs {
			os.RemoveAll(d)
			os.Remove(strings.TrimSuffix(d, ".parts"))
		}
	}
	if _, err := c.DB.Exec(`DELETE FROM service_keys WHERE id = ?`, id); err != nil {
		return err
	}
	c.Log.Info("service key deleted", "name", k.Name)
	return nil
}

// ServiceAccess checks an access key and returns the key together with the
// access to its folder. The caller verifies the secret.
func (c *Core) ServiceAccess(accessKey string) (*ServiceKey, *Access, error) {
	k, err := scanServiceKey(c.DB.QueryRow(`SELECT `+serviceKeyCols+` FROM service_keys WHERE access_key = ?`, accessKey))
	if err != nil {
		return nil, nil, ErrUnauthorized
	}
	s, err := c.ServicesSpace()
	if err != nil {
		return nil, nil, err
	}
	if err := c.ensureServiceFolder(s, k.Folder); err != nil {
		return nil, nil, err
	}
	a := &Access{Ref: "service:" + strconv.FormatInt(k.ID, 10), Space: s, Base: k.Folder, CanWrite: k.CanWrite, Label: k.Name}
	return k, a, nil
}

// TouchServiceKey records when and from where a key was last used.
func (c *Core) TouchServiceKey(k *ServiceKey, ip string) {
	if now()-k.LastUsedAt < 60_000 && k.LastIP == ip {
		return
	}
	c.DB.Exec(`UPDATE service_keys SET last_used_at = ?, last_ip = ? WHERE id = ?`, now(), ip, k.ID)
}

// ServicesSpace returns the shared drive holding the folders of the
// services and creates it on first use, with all admins as members.
func (c *Core) ServicesSpace() (*Space, error) {
	c.servicesMu.Lock()
	defer c.servicesMu.Unlock()
	if id, _ := strconv.ParseInt(c.getSetting("services_space"), 10, 64); id > 0 {
		if s, err := c.GetSpace(id); err == nil {
			return s, nil
		}
	}
	var members []Member
	if rows, err := c.DB.Query(`SELECT id FROM users WHERE is_admin = 1`); err == nil {
		for rows.Next() {
			var uid int64
			rows.Scan(&uid)
			members = append(members, Member{UserID: uid, CanWrite: true})
		}
		rows.Close()
	}
	id, err := c.CreateSharedSpace(KindTeam, servicesSpaceName, "", members)
	if errors.Is(err, ErrExists) {
		err = c.DB.QueryRow(`SELECT id FROM spaces WHERE kind = ? AND name = ?`, KindTeam, servicesSpaceName).Scan(&id)
	}
	if err != nil {
		return nil, err
	}
	c.setSetting("services_space", strconv.FormatInt(id, 10))
	return c.GetSpace(id)
}

// ensureServiceFolder (re)creates the folder of a service, e.g. after an
// admin deleted it.
func (c *Core) ensureServiceFolder(s *Space, folder string) error {
	if fi, _, err := s.Union.Stat(folder); err == nil {
		if !fi.IsDir() {
			return ErrExists
		}
		return nil
	}
	if err := s.Union.Mkdir(folder); err != nil && !errors.Is(err, fs.ErrExist) {
		return mapFSErr(err)
	}
	c.indexPathChain(s, folder)
	c.publishChange(s.ID, "")
	return nil
}

// newAccessKey looks like an AWS key id: "HD" and 18 capitals or digits.
func newAccessKey() string {
	return "HD" + randomChars(18, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
}

// newSecret is 40 letters and digits, so it can be pasted anywhere.
func newSecret() string {
	return randomChars(40, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789")
}

func randomChars(n int, alphabet string) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		b[i] = alphabet[v.Int64()]
	}
	return string(b)
}
