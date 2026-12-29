package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Auth has two credentials. The CLI token is a private file that `agctl` reads. A browser gets its own
// expiring token by entering a one-time code from `agctl login`.
//
// Browser tokens are sent in a header, not a cookie: cookies on localhost are shared by every port, so
// a dev server started by an agent would receive them.
type Auth struct {
	dir string
	cli string

	mu       sync.Mutex
	sessions map[string]time.Time // sha256 of token -> expiry
	code     string
	codeEnds time.Time
	tries    int
}

const (
	tokenFile       = "api-token"
	sessionsFile    = "browser-sessions.json"
	browserLifetime = 12 * time.Hour
	codeLifetime    = 5 * time.Minute
	codeTries       = 5
)

var errBadCode = errors.New("that code is wrong or has expired; run agctl login again")

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// OpenAuth loads or creates the CLI token.
func OpenAuth(stateDir string) (*Auth, error) {
	a := &Auth{dir: stateDir, sessions: map[string]time.Time{}}
	path := filepath.Join(stateDir, tokenFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if a.cli, err = randomToken(); err != nil {
			return nil, err
		}
		return a, os.WriteFile(path, []byte(a.cli), 0o600)
	}
	if err != nil {
		return nil, err
	}
	if a.cli = strings.TrimSpace(string(b)); len(a.cli) < 32 {
		return nil, fmt.Errorf("%s is damaged; delete it to create a new one", path)
	}
	if b, err := os.ReadFile(filepath.Join(stateDir, sessionsFile)); err == nil {
		_ = json.Unmarshal(b, &a.sessions)
	}
	return a, nil
}

// ReadCLIToken returns the token for a client running as the same user.
func ReadCLIToken(stateDir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, tokenFile))
	return strings.TrimSpace(string(b)), err
}

func hash(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

func (a *Auth) isCLI(token string) bool {
	return subtle.ConstantTimeCompare([]byte(hash(token)), []byte(hash(a.cli))) == 1
}

func (a *Auth) valid(token string) bool {
	if token == "" {
		return false
	}
	if a.isCLI(token) {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Now().Before(a.sessions[hash(token)])
}

// NewCode replaces any earlier one-time code.
func (a *Auth) NewCode() (string, time.Time, error) {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789" // no look-alikes
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.code, a.codeEnds, a.tries = string(b), time.Now().Add(codeLifetime), 0
	return a.code[:5] + "-" + a.code[5:], a.codeEnds, nil
}

// Redeem exchanges a one-time code for a browser token.
func (a *Auth) Redeem(code string) (string, time.Time, error) {
	code = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tries++
	if a.code == "" || a.tries > codeTries || time.Now().After(a.codeEnds) || subtle.ConstantTimeCompare([]byte(code), []byte(a.code)) != 1 {
		if a.tries >= codeTries {
			a.code = ""
		}
		return "", time.Time{}, errBadCode
	}
	a.code = ""
	token, err := randomToken()
	if err != nil {
		return "", time.Time{}, err
	}
	ends := time.Now().Add(browserLifetime).UTC()
	a.sessions[hash(token)] = ends
	return token, ends, a.saveLocked()
}

// Revoke ends a browser token.
func (a *Auth) Revoke(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, hash(token))
	_ = a.saveLocked()
}

func (a *Auth) saveLocked() error {
	for h, ends := range a.sessions {
		if time.Now().After(ends) {
			delete(a.sessions, h)
		}
	}
	b, err := json.Marshal(a.sessions)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(a.dir, sessionsFile), b, 0o600)
}
