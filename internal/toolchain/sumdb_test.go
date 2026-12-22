package toolchain

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/mod/sumdb"
	"golang.org/x/mod/sumdb/note"
)

// fakeSumDB is a real checksum database served locally, with its own key.
type fakeSumDB struct {
	signer, key string
}

func newFakeSumDB(t *testing.T) fakeSumDB {
	t.Helper()
	signer, key, err := note.GenerateKey(rand.Reader, "sum.example.org")
	if err != nil {
		t.Fatal(err)
	}
	return fakeSumDB{signer, key}
}

// serve starts a server whose records contain sum. Servers started from the
// same fakeSumDB sign with the same key but have independent histories.
func (db fakeSumDB) serve(t *testing.T, sum string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	h := sumdb.NewServer(sumdb.NewTestServer(db.signer, func(path, vers string) ([]byte, error) {
		return fmt.Appendf(nil, "%s %s %s\n%s %s/go.mod h1:mod=\n", path, vers, sum, path, vers), nil
	}))
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func (db fakeSumDB) ops(url, dir string) *sumdbOps {
	return &sumdbOps{key: db.key, url: url, dir: dir, client: http.DefaultClient, config: map[string][]byte{}}
}

func TestSumDBLookupAndCache(t *testing.T) {
	db := newFakeSumDB(t)
	srv, requests := db.serve(t, "h1:good=")
	dir := t.TempDir()
	want := []string{ModulePath + " v1.0.0 h1:good="}

	got, err := sumdb.NewClient(db.ops(srv.URL, dir)).Lookup(ModulePath, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("Lookup = %q, want %q", got, want)
	}
	if requests.Load() == 0 {
		t.Fatal("the first lookup didn't contact the server")
	}

	// A later run is answered, and still verified, from the cache.
	requests.Store(0)
	got, err = sumdb.NewClient(db.ops(srv.URL, dir)).Lookup(ModulePath, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("cached Lookup = %q, want %q", got, want)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("cached lookup made %d requests", n)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, "cache", "*", "*", "*", ".tile-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}
}

func TestSumDBRejectsWrongKey(t *testing.T) {
	srv, _ := newFakeSumDB(t).serve(t, "h1:evil=")
	other := newFakeSumDB(t)
	if lines, err := sumdb.NewClient(other.ops(srv.URL, t.TempDir())).Lookup(ModulePath, "v1.0.0"); err == nil {
		t.Errorf("accepted %q signed by an unknown key", lines)
	}
}

// The saved tree head lets a later run notice a database that rewrote its
// history, even though everything it serves is correctly signed.
func TestSumDBDetectsRewrittenHistory(t *testing.T) {
	db := newFakeSumDB(t)
	dir := t.TempDir()
	honest, _ := db.serve(t, "h1:good=")
	if _, err := sumdb.NewClient(db.ops(honest.URL, dir)).Lookup(ModulePath, "v1.0.0"); err != nil {
		t.Fatal(err)
	}

	forked, _ := db.serve(t, "h1:evil=")
	// Give the fork a longer history than the one already seen.
	if _, err := sumdb.NewClient(db.ops(forked.URL, t.TempDir())).Lookup(ModulePath, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	lines, err := sumdb.NewClient(db.ops(forked.URL, dir)).Lookup(ModulePath, "v2.0.0")
	// The sumdb client doesn't wrap the errors it returns.
	if err == nil || !strings.Contains(err.Error(), sumdb.ErrSecurity.Error()) {
		t.Errorf("Lookup = %q, %v; want a security error", lines, err)
	}
}

func TestSumDBServerError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	ops := newFakeSumDB(t).ops(srv.URL, t.TempDir())
	if data, err := ops.ReadRemote("/latest"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("ReadRemote = %q, %v; want the HTTP status", data, err)
	}
	srv.Close()
	if data, err := ops.ReadRemote("/latest"); err == nil {
		t.Errorf("ReadRemote = %q from a closed server", data)
	}
}

func TestSumDBConfig(t *testing.T) {
	db := newFakeSumDB(t)
	dir := t.TempDir()
	const latest = "sum.example.org/latest"
	ops := db.ops("", dir)

	if key, err := ops.ReadConfig("key"); err != nil || string(key) != db.key {
		t.Errorf("key = %q, %v", key, err)
	}
	// sumdb.ClientOps: a missing "latest" file is empty, not an error.
	if data, err := ops.ReadConfig(latest); err != nil || data == nil || len(data) != 0 {
		t.Errorf("missing config = %#v, %v; want empty", data, err)
	}
	if err := ops.WriteConfig(latest, nil, []byte("one")); err != nil {
		t.Fatal(err)
	}
	// It is remembered both in this process and by the next one.
	for name, o := range map[string]*sumdbOps{"same": ops, "new": db.ops("", dir)} {
		if data, err := o.ReadConfig(latest); err != nil || string(data) != "one" {
			t.Errorf("%s process read %q, %v", name, data, err)
		}
	}
	// Writes must be based on the current content, wherever it was read from.
	for name, o := range map[string]*sumdbOps{"same": ops, "new": db.ops("", dir)} {
		if err := o.WriteConfig(latest, []byte("stale"), []byte("two")); !errors.Is(err, sumdb.ErrWriteConflict) {
			t.Errorf("%s process: stale write err = %v, want ErrWriteConflict", name, err)
		}
	}
	if err := db.ops("", dir).WriteConfig(latest, []byte("one"), []byte("two")); err != nil {
		t.Errorf("write based on current content: %v", err)
	}

	// An unreadable file isn't the same as a missing one: treating it as empty
	// would silently drop the consistency check.
	unreadable := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unreadable, "config", latest), 0o755); err != nil {
		t.Fatal(err)
	}
	if data, err := db.ops("", unreadable).ReadConfig(latest); err == nil {
		t.Errorf("unreadable config = %q, want an error", data)
	}
}

// Names come from the server, so they must not escape the cache directory.
func TestSumDBNamesStayInCache(t *testing.T) {
	parent := t.TempDir()
	ops := newFakeSumDB(t).ops("", filepath.Join(parent, "sumdb"))
	for _, name := range []string{"../../escape1", "/../../escape2", "a/../../../escape3", "/abs"} {
		ops.WriteCache(name, []byte("x"))
		if data, err := ops.ReadCache(name); err != nil || string(data) != "x" {
			t.Errorf("ReadCache(%q) = %q, %v", name, data, err)
		}
		if err := ops.WriteConfig(name, nil, []byte("x")); err != nil {
			t.Errorf("WriteConfig(%q): %v", name, err)
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sumdb" {
		t.Errorf("files outside the cache directory: %v", entries)
	}
}

// Caching is best effort, but a failed write must not leave litter.
func TestSumDBFailedCacheWriteCleansUp(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cache", "tile", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	ops := newFakeSumDB(t).ops("", dir)
	ops.WriteCache("tile", []byte("x"))       // the destination is a directory
	ops.WriteCache("tile/child/x", []byte{1}) // unaffected
	entries, err := os.ReadDir(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("cache directory has %v, want only tile", entries)
	}
	if data, err := ops.ReadCache("tile/child/x"); err != nil || !slices.Equal(data, []byte{1}) {
		t.Errorf("ReadCache = %v, %v", data, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewSumDBUsesClientAndPublicDatabase(t *testing.T) {
	var hosts []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Scheme+"://"+r.URL.Host)
		return nil, errors.New("refused by test")
	})}
	if _, err := NewSumDB(t.TempDir(), client).Lookup(ModulePath, "v1.0.0"); err == nil || !strings.Contains(err.Error(), "refused by test") {
		t.Errorf("err = %v, want the client's error", err)
	}
	if len(hosts) == 0 || hosts[0] != "https://sum.golang.org" {
		t.Errorf("contacted %q, want https://sum.golang.org", hosts)
	}
}
