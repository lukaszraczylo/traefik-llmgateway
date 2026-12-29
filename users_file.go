package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// reloadEvery is the minimum interval between users-file mtime checks on the
// request path. maybeReload never stats the file more often than this, even
// under heavy concurrent traffic.
const reloadEvery = 5 * time.Second

// maxUsersFileBytes caps how much of the users file load reads. A real file
// is a few KiB to a few MiB; the cap only stops an oversized file from being
// read into memory on the request path.
const maxUsersFileBytes = 16 << 20

// usersFile is a JSON-encoded file of API-key users at path, in the shape
// {"users":[{"name":...,"group":...,"apiKey":...,"limits":{...}}]}.
type usersFile struct {
	path string
}

// newUsersFile returns a usersFile reading from path. It does not touch the
// filesystem — call load to read and parse the file.
func newUsersFile(path string) *usersFile {
	return &usersFile{path: path}
}

// usersFileDoc is the on-disk shape of a users file.
type usersFileDoc struct {
	Users []*UserConfig `json:"users"`
}

// load reads and parses uf's file. path is operator-supplied middleware
// configuration, not untrusted request input.
func (uf *usersFile) load() ([]*UserConfig, error) {
	f, err := os.Open(uf.path) // #nosec G304 -- operator-supplied users file path from middleware config
	if err != nil {
		return nil, fmt.Errorf("llmgateway: cannot read users file %q: %w", uf.path, err)
	}
	defer f.Close() //nolint:errcheck // read-only close; nothing actionable on failure
	b, err := io.ReadAll(io.LimitReader(f, maxUsersFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("llmgateway: cannot read users file %q: %w", uf.path, err)
	}
	if len(b) > maxUsersFileBytes {
		return nil, fmt.Errorf("llmgateway: users file %q exceeds %d bytes", uf.path, maxUsersFileBytes)
	}
	var doc usersFileDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("llmgateway: cannot parse users file %q: %w", uf.path, err)
	}
	return doc.Users, nil
}

// gatewayLogger is the logging surface maybeReload needs. *Gateway
// implements it (see logger.go); authStore depends on this small interface
// rather than *Gateway directly, so the reload path can be tested without an
// HTTP handler chain.
type gatewayLogger interface {
	logf(format string, args ...any)
	errorf(format string, args ...any)
}

// maybeReload reloads file users when reloadEvery has passed and the mtime
// changed. It runs on the request path, so it must be cheap and never panic: on
// any error it logs (once per distinct error and mtime) and keeps the last good
// set. It returns true only when the user set was replaced; ServeHTTP runs the
// costlier limiter.pruneRejections only then.
func (a *authStore) maybeReload() bool {
	if a.usersFile == nil {
		return false
	}

	// TryLock: a reload can block on file I/O, and other requests must not
	// queue behind it. They skip this cycle.
	if !a.reloadMu.TryLock() {
		return false
	}
	defer a.reloadMu.Unlock()

	now := a.nowFn()
	if now.Sub(a.lastCheck) < reloadEvery {
		return false
	}
	a.lastCheck = now

	info, statErr := os.Stat(a.usersFile.path)
	if statErr != nil {
		// A stat failure has no mtime, so the zero time makes the dedup depend
		// on the error text.
		a.logReloadError(time.Time{}, "llmgateway: cannot stat users file %q: %v", a.usersFile.path, statErr)
		return false
	}
	// Equal, not After: a restore or cp -p can move mtime backward.
	if info.ModTime().Equal(a.lastModTime) {
		// The loaded content is current again, for example after a restore.
		a.noteReload(false)
		return false
	}

	users, err := a.usersFile.load()
	if err != nil {
		a.logReloadError(info.ModTime(), "llmgateway: users file %q reload failed: %v", a.usersFile.path, err)
		return false
	}

	a.mu.RLock()
	prevCount := a.fileUserCount
	a.mu.RUnlock()

	if err := a.replaceFileUsers(users); err != nil {
		a.logReloadError(info.ModTime(), "llmgateway: users file %q reload rejected: %v", a.usersFile.path, err)
		return false
	}
	a.lastModTime = info.ModTime()
	// Clear the dedup key, so a later failure logs at once.
	a.lastReloadErrMsg = ""
	a.lastReloadErrModTime = time.Time{}
	a.noteReload(false)

	if len(users) != prevCount {
		a.log.logf("llmgateway: users file %q reload: user count changed from %d to %d", a.usersFile.path, prevCount, len(users))
	}
	return true
}

// logReloadError logs a reload failure only when the message or the file mtime
// is new: the retry every reloadEvery is intentional, a log line each time is
// not.
func (a *authStore) logReloadError(modTime time.Time, format string, args ...any) {
	a.noteReload(true)
	msg := fmt.Sprintf(format, args...)
	if msg == a.lastReloadErrMsg && modTime.Equal(a.lastReloadErrModTime) {
		return
	}
	a.lastReloadErrMsg = msg
	a.lastReloadErrModTime = modTime
	a.log.errorf("%s", msg)
}

func (a *authStore) noteReload(failed bool) {
	if a.reloadState != nil {
		a.reloadState(failed)
	}
}
