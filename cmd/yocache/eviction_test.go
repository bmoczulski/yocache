package main

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- EvictionManager tests ---

type stubPolicy struct {
	name   string
	toFree int64
	called bool
}

func (s *stubPolicy) Name() string { return s.name }
func (s *stubPolicy) Evict(_ int64) (int64, error) {
	s.called = true
	return s.toFree, nil
}

func TestEvictionManagerNil(t *testing.T) {
	var m *EvictionManager
	freed, err := m.TryFree(100)
	if err != nil {
		t.Errorf("nil manager: unexpected error: %v", err)
	}
	if freed != 0 {
		t.Errorf("nil manager: freed = %d, want 0", freed)
	}
}

func TestEvictionManagerEmpty(t *testing.T) {
	m := &EvictionManager{log: slog.Default()}
	freed, err := m.TryFree(100)
	if err != nil {
		t.Errorf("empty manager: unexpected error: %v", err)
	}
	if freed != 0 {
		t.Errorf("empty manager: freed = %d, want 0", freed)
	}
}

func TestEvictionManagerSinglePolicy(t *testing.T) {
	p := &stubPolicy{name: "stub", toFree: 200}
	m := &EvictionManager{policies: []EvictionPolicy{p}, log: slog.Default()}
	freed, err := m.TryFree(100)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if freed != 200 {
		t.Errorf("freed = %d, want 200", freed)
	}
}

func TestEvictionManagerChained(t *testing.T) {
	// First policy frees 30, second frees 80 — together they cover 100.
	p1 := &stubPolicy{name: "first", toFree: 30}
	p2 := &stubPolicy{name: "second", toFree: 80}
	m := &EvictionManager{policies: []EvictionPolicy{p1, p2}, log: slog.Default()}
	freed, err := m.TryFree(100)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if freed != 110 {
		t.Errorf("freed = %d, want 110", freed)
	}
	if !p1.called || !p2.called {
		t.Errorf("expected both policies called: p1=%v p2=%v", p1.called, p2.called)
	}
}

func TestEvictionManagerEarlyExit(t *testing.T) {
	// First policy frees enough — second must not be called.
	p1 := &stubPolicy{name: "first", toFree: 150}
	p2 := &stubPolicy{name: "second", toFree: 100}
	m := &EvictionManager{policies: []EvictionPolicy{p1, p2}, log: slog.Default()}
	m.TryFree(100)
	if p2.called {
		t.Error("second policy called even though first already freed enough")
	}
}

// --- LRUPolicy tests ---

func newTestLRUPolicy(t *testing.T, storeDir string, qt *quotaTracker) (*LRUPolicy, *blobInventory) {
	t.Helper()
	inv, _ := newTestInventory(t)
	p := &LRUPolicy{
		inventory: inv,
		stores:    map[string]string{"sstate": storeDir},
		quota:     qt,
		ledger:    nil, // nil ledger is a no-op
		log:       slog.Default(),
	}
	return p, inv
}

func writeTestBlob(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestLRUPolicyEvictBasic(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}

	writeTestBlob(t, dir, "a.tgz", make([]byte, 100))
	writeTestBlob(t, dir, "b.tgz", make([]byte, 200))
	writeTestBlob(t, dir, "c.tgz", make([]byte, 300))

	p, inv := newTestLRUPolicy(t, dir, qt)
	_, db := newTestInventory(t) // only used via inv returned above — reuse the same inv
	_ = db

	// Seed inventory: a is oldest, then b, then c.
	insertBlobAt(t, inv.db, "sstate", "a.tgz", 100, 100)
	insertBlobAt(t, inv.db, "sstate", "b.tgz", 200, 200)
	insertBlobAt(t, inv.db, "sstate", "c.tgz", 300, 300)
	qt.used.Store(600)

	// Need 250 bytes — LRU evicts a (100) then b (200) = 300 freed.
	freed, err := p.Evict(250)
	if err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if freed != 300 {
		t.Errorf("freed = %d, want 300", freed)
	}
	if qt.Used() != 300 {
		t.Errorf("quota used = %d, want 300", qt.Used())
	}

	// a and b removed from disk.
	if _, err := os.Stat(filepath.Join(dir, "a.tgz")); !os.IsNotExist(err) {
		t.Error("a.tgz still on disk after eviction")
	}
	if _, err := os.Stat(filepath.Join(dir, "b.tgz")); !os.IsNotExist(err) {
		t.Error("b.tgz still on disk after eviction")
	}
	// c untouched.
	if _, err := os.Stat(filepath.Join(dir, "c.tgz")); err != nil {
		t.Errorf("c.tgz unexpectedly gone: %v", err)
	}

	// a and b gone from inventory.
	cands, _ := inv.LRUCandidates(10)
	if len(cands) != 1 || cands[0].Path != "c.tgz" {
		t.Errorf("inventory after eviction: %v, want [c.tgz]", cands)
	}
}

func TestLRUPolicyEvictPartial(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}

	writeTestBlob(t, dir, "only.tgz", make([]byte, 50))
	p, inv := newTestLRUPolicy(t, dir, qt)
	insertBlobAt(t, inv.db, "sstate", "only.tgz", 50, 1000)
	qt.used.Store(50)

	// Ask for 200 but only 50 available.
	freed, err := p.Evict(200)
	if err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if freed != 50 {
		t.Errorf("freed = %d, want 50 (partial)", freed)
	}
	if qt.Used() != 0 {
		t.Errorf("quota used = %d, want 0", qt.Used())
	}
}

func TestLRUPolicyEvictStaleInventoryEntry(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}

	// Write b on disk but not a — a is a stale inventory entry (external delete).
	writeTestBlob(t, dir, "b.tgz", make([]byte, 200))

	p, inv := newTestLRUPolicy(t, dir, qt)
	insertBlobAt(t, inv.db, "sstate", "a.tgz", 100, 100) // stale: file is gone
	insertBlobAt(t, inv.db, "sstate", "b.tgz", 200, 200)
	qt.used.Store(200) // only b is real

	// Need 150. a is stale (ErrNotExist tolerated, not counted as freed).
	// b is evicted for 200 freed.
	freed, err := p.Evict(150)
	if err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if freed != 200 {
		t.Errorf("freed = %d, want 200", freed)
	}

	// Both removed from inventory.
	cands, _ := inv.LRUCandidates(10)
	if len(cands) != 0 {
		t.Errorf("inventory not empty after eviction: %v", cands)
	}
}

func TestLRUPolicyKindScopedName(t *testing.T) {
	p := &LRUPolicy{kind: "sstate"}
	if got := p.Name(); got != "lru-sstate" {
		t.Errorf("Name() = %q, want lru-sstate", got)
	}
	all := &LRUPolicy{}
	if got := all.Name(); got != "lru" {
		t.Errorf("Name() = %q, want lru", got)
	}
}

func TestLRUPolicyEvictKindScoped(t *testing.T) {
	// sstate is trimmed before downloads: a kind-scoped "lru-sstate"
	// policy must evict sstate blobs and never touch downloads, even when
	// downloads are older and would otherwise be evicted first.
	sstateDir := t.TempDir()
	downloadsDir := t.TempDir()
	qt := &quotaTracker{limit: 10000}

	writeTestBlob(t, sstateDir, "s.tgz", make([]byte, 100))
	writeTestBlob(t, downloadsDir, "d.tar.gz", make([]byte, 500))

	inv, _ := newTestInventory(t)
	p := &LRUPolicy{
		inventory: inv,
		stores:    map[string]string{"sstate": sstateDir},
		quota:     qt,
		ledger:    nil,
		log:       slog.Default(),
		kind:      "sstate",
	}

	// downloads entry is oldest (would be first in unscoped LRU order) but
	// must be excluded entirely.
	insertBlobAt(t, inv.db, "downloads", "d.tar.gz", 500, 100)
	insertBlobAt(t, inv.db, "sstate", "s.tgz", 100, 200)
	qt.used.Store(600)

	freed, err := p.Evict(50)
	if err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if freed != 100 {
		t.Errorf("freed = %d, want 100 (only sstate evicted)", freed)
	}
	if qt.Used() != 500 {
		t.Errorf("quota used = %d, want 500 (downloads untouched)", qt.Used())
	}

	// sstate blob gone from disk and inventory.
	if _, err := os.Stat(filepath.Join(sstateDir, "s.tgz")); !os.IsNotExist(err) {
		t.Error("s.tgz still on disk after eviction")
	}
	// downloads blob untouched on disk and still in inventory.
	if _, err := os.Stat(filepath.Join(downloadsDir, "d.tar.gz")); err != nil {
		t.Errorf("d.tar.gz unexpectedly gone: %v", err)
	}
	cands, _ := inv.LRUCandidates(10)
	if len(cands) != 1 || cands[0].Path != "d.tar.gz" {
		t.Errorf("inventory after eviction: %v, want [d.tar.gz]", cands)
	}
}

func TestLRUPolicyEvictUnknownKind(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}

	writeTestBlob(t, dir, "a.tgz", make([]byte, 100))

	p, inv := newTestLRUPolicy(t, dir, qt)
	// Seed a blob under a kind the policy doesn't manage.
	insertBlobAt(t, inv.db, "ghost", "a.tgz", 100, 100)
	// Seed a normal blob so eviction has something to do.
	insertBlobAt(t, inv.db, "sstate", "a.tgz", 100, 200)
	qt.used.Store(100)

	freed, err := p.Evict(50)
	if err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if freed != 100 {
		t.Errorf("freed = %d, want 100", freed)
	}

	// Ghost entry cleaned up from inventory.
	cands, _ := inv.LRUCandidates(10)
	if len(cands) != 0 {
		t.Errorf("inventory not empty after eviction: %v", cands)
	}
}

// --- Group eviction + hash-equiv cleanup tests ---

func TestLRUPolicyEvictGroupTogether(t *testing.T) {
	// Unsigned sstate is an archive plus its .siginfo; signed sstate adds a
	// .sig. Either way the whole group must go in one pass.
	for _, signed := range []bool{false, true} {
		name := "unsigned"
		if signed {
			name = "signed"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			qt := &quotaTracker{limit: 10000}

			archivePath := "sstate:ninja-native::1.13.2:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst"
			siginfoPath := archivePath + ".siginfo"
			sigPath := archivePath + ".sig"
			writeTestBlob(t, dir, archivePath, make([]byte, 1000))
			writeTestBlob(t, dir, siginfoPath, make([]byte, 20))

			p, inv := newTestLRUPolicy(t, dir, qt)
			// The siginfo is much colder than the archive — under plain
			// per-row LRU it alone would be picked first, orphaning the
			// archive. Grouped eviction must take every member together, in
			// one pass, for a small ask.
			insertBlobAt(t, inv.db, "sstate", siginfoPath, 20, 50)
			insertBlobAt(t, inv.db, "sstate", archivePath, 1000, 500)
			want := int64(1020)
			if signed {
				writeTestBlob(t, dir, sigPath, make([]byte, 5))
				insertBlobAt(t, inv.db, "sstate", sigPath, 5, 300)
				want += 5
			}
			qt.used.Store(want)

			freed, err := p.Evict(10)
			if err != nil {
				t.Fatalf("Evict: %v", err)
			}
			if freed != want {
				t.Errorf("freed = %d, want %d (all siblings evicted together)", freed, want)
			}
			if _, err := os.Stat(filepath.Join(dir, archivePath)); !os.IsNotExist(err) {
				t.Error("archive still on disk — group eviction left a sibling behind")
			}
			if _, err := os.Stat(filepath.Join(dir, siginfoPath)); !os.IsNotExist(err) {
				t.Error("siginfo still on disk")
			}
			if _, err := os.Stat(filepath.Join(dir, sigPath)); !os.IsNotExist(err) {
				t.Error("sig still on disk")
			}
		})
	}
}

func TestLRUPolicyEvictCleansUpHashEquiv(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}
	inv, db := newTestInventory(t)
	hstore := &hashEquivStore{db: db}

	archivePath := "sstate:ninja-native::1.13.2:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst"
	checksum := sstateChecksum(archivePath)
	writeTestBlob(t, dir, archivePath, make([]byte, 100))
	insertBlobAt(t, db, "sstate", archivePath, 100, 100)
	qt.used.Store(100)

	if _, err := hstore.insertUnihash("m", "task1", checksum); err != nil {
		t.Fatalf("insertUnihash: %v", err)
	}

	p := &LRUPolicy{
		inventory: inv,
		stores:    map[string]string{"sstate": dir},
		quota:     qt,
		ledger:    nil,
		hashEquiv: hstore,
		log:       slog.Default(),
		kind:      "sstate",
	}

	if _, err := p.Evict(50); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if _, ok, _ := hstore.getEquivalent("m", "task1"); ok {
		t.Error("hash-equiv entry survived eviction of its backing blob")
	}
}

func TestLRUPolicyEvictPromotesHashEquivToEquivalent(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}
	inv, db := newTestInventory(t)
	hstore := &hashEquivStore{db: db, requireSstate: true}

	// Two archives of the same task output under different unihashes; the
	// older-accessed one gets evicted.
	oldPath := "sstate:ninja-native::1.13.2:r0::14:aaaa_patch.tar.zst"
	keepPath := "sstate:ninja-native::1.13.2:r0::14:bbbb_patch.tar.zst"
	writeTestBlob(t, dir, oldPath, make([]byte, 100))
	writeTestBlob(t, dir, keepPath, make([]byte, 100))
	insertBlobAt(t, db, "sstate", oldPath, 100, 100)
	insertBlobAt(t, db, "sstate", keepPath, 100, 200)
	qt.used.Store(200)

	for _, r := range []struct{ task, uni string }{{"task1", "aaaa"}, {"task2", "bbbb"}} {
		if _, err := hstore.insertUnihash("m", r.task, r.uni); err != nil {
			t.Fatalf("insertUnihash: %v", err)
		}
		if _, err := hstore.insertOuthash(outhashRecord{Method: "m", Outhash: "out", Taskhash: r.task}); err != nil {
			t.Fatalf("insertOuthash: %v", err)
		}
	}

	p := &LRUPolicy{
		inventory: inv,
		stores:    map[string]string{"sstate": dir},
		quota:     qt,
		hashEquiv: hstore,
		log:       slog.Default(),
		kind:      "sstate",
	}
	if _, err := p.Evict(50); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if u, ok, _ := hstore.getEquivalent("m", "task1"); !ok || u != "bbbb" {
		t.Fatalf("task1 = %q ok=%v after evicting aaaa, want moved to bbbb", u, ok)
	}
}

// TestLRUPolicyEvictPartialFailureLeavesGroupAndHashEquivIntact makes one
// sibling in a group undeletable (a non-empty directory in its place, so
// os.Remove fails with a real error, not ErrNotExist) and confirms the
// group is treated as not-fully-evicted: the removable sibling is still
// freed individually, but the hash-equiv entry is left alone rather than
// pointing at a blob that (from bitbake's perspective) may still exist.
func TestLRUPolicyEvictPartialFailureLeavesGroupAndHashEquivIntact(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 10000}
	inv, db := newTestInventory(t)
	hstore := &hashEquivStore{db: db}

	archivePath := "sstate:ninja-native::1.13.2:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst"
	siginfoPath := archivePath + ".siginfo"
	checksum := sstateChecksum(archivePath)

	writeTestBlob(t, dir, siginfoPath, make([]byte, 20))
	// Stand in for the archive with a non-empty directory: os.Remove on it
	// fails (ENOTEMPTY), unlike a missing file (ErrNotExist).
	stuckDir := filepath.Join(dir, archivePath)
	if err := os.MkdirAll(stuckDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuckDir, "inner"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	insertBlobAt(t, db, "sstate", siginfoPath, 20, 100)
	insertBlobAt(t, db, "sstate", archivePath, 1000, 100)
	qt.used.Store(1020)

	if _, err := hstore.insertUnihash("m", "task1", checksum); err != nil {
		t.Fatalf("insertUnihash: %v", err)
	}

	p := &LRUPolicy{
		inventory: inv,
		stores:    map[string]string{"sstate": dir},
		quota:     qt,
		ledger:    nil,
		hashEquiv: hstore,
		log:       slog.Default(),
		kind:      "sstate",
	}

	freed, err := p.Evict(2000)
	if err == nil {
		t.Error("Evict: no error, though it fell short because of the stuck archive")
	}
	if freed != 20 {
		t.Errorf("freed = %d, want 20 (only the removable sibling)", freed)
	}
	if qt.Used() != 1000 {
		t.Errorf("quota used = %d, want 1000 (only siginfo released)", qt.Used())
	}
	if _, ok, _ := hstore.getEquivalent("m", "task1"); !ok {
		t.Error("hash-equiv entry deleted even though a sibling failed to be removed")
	}
	cands, _ := inv.LRUCandidatesByKind("sstate", 10)
	if len(cands) != 1 || cands[0].Path != archivePath {
		t.Errorf("inventory after partial eviction = %v, want [%s] still present", cands, archivePath)
	}
}

func TestWeightedLRUPolicyName(t *testing.T) {
	p := &LRUPolicy{kind: "sstate", weighted: true}
	if got := p.Name(); got != "weighted-lru-sstate" {
		t.Errorf("Name() = %q, want weighted-lru-sstate", got)
	}
}

func setCosts(t *testing.T, inv *blobInventory, path string, rebuildMS, buildMS sql.NullInt64, pn, build string) {
	t.Helper()
	if _, err := inv.db.Exec(`UPDATE blobs SET rebuild_ms = ?, build_ms = ?, pn = ?, buildname = ? WHERE path = ?`,
		rebuildMS, buildMS, sql.NullString{String: pn, Valid: pn != ""}, sql.NullString{String: build, Valid: build != ""}, path); err != nil {
		t.Fatalf("set costs %s: %v", path, err)
	}
}

func ms(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

// TestWeightedCandidatesCostSources pins time and size so only the cost
// differs: the client's rebuild_ms wins over the recipe total, which wins
// over the archive's own build_ms, then the fallback; a cost under
// minRebuildMS counts as minRebuildMS. Cheapest goes first.
func TestWeightedCandidatesCostSources(t *testing.T) {
	inv, db := newTestInventory(t)
	if _, err := db.Exec(`INSERT INTO recipe_builds (pn, buildname, build_ms) VALUES ('rb', 'b1', 20000)`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path    string
		rebuild sql.NullInt64
		build   sql.NullInt64
		pn, bn  string
	}{
		{"cc/cc/sstate:own::1:r0::14:cccc_package.tgz", sql.NullInt64{}, ms(40000), "own", "b1"},       // 40 s
		{"aa/aa/sstate:cli::1:r0::14:aaaa_package.tgz", ms(10000), ms(1e9), "rb", "b1"},                // 10 s: client wins
		{"dd/dd/sstate:none::1:r0::14:dddd_package.tgz", sql.NullInt64{}, sql.NullInt64{}, "none", ""}, // 60 s fallback
		{"bb/bb/sstate:rb::1:r0::14:bbbb_package.tgz", sql.NullInt64{}, ms(5000), "rb", "b1"},          // 20 s: recipe total
		{"ee/ee/sstate:tiny::1:r0::14:eeee_package.tgz", ms(1), sql.NullInt64{}, "tiny", ""},           // 1 ms → 1 s floor
	} {
		insertBlobAt(t, db, "sstate", c.path, 100, 1000)
		setCosts(t, inv, c.path, c.rebuild, c.build, c.pn, c.bn)
	}
	groups, err := inv.WeightedGroupCandidatesByKind("sstate", 2000, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, gr := range groups {
		got = append(got, sstatePN(gr.Members[0].Path))
	}
	want := []string{"tiny", "cli", "rb", "own", "none"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// TestWeightedLRUPolicyEvictsBigCheapFirst: plain LRU would evict the
// oldest group, a small one that takes an hour to rebuild; weighted LRU
// evicts the newer, bigger and cheap one instead, archive and sidecar
// together. The expensive group is not protected: it goes next.
func TestWeightedLRUPolicyEvictsBigCheapFirst(t *testing.T) {
	dir := t.TempDir()
	qt := &quotaTracker{limit: 100000}
	inv, db := newTestInventory(t)
	p := &LRUPolicy{inventory: inv, stores: map[string]string{"sstate": dir}, quota: qt,
		log: slog.Default(), kind: "sstate", weighted: true}

	now := time.Now().Unix()
	small := "sstate:gcc::1:r0::14:aaaa_package.tgz"
	big := "sstate:image::1:r0::14:bbbb_deploy.tgz"
	for _, b := range []struct {
		path string
		size int64
		at   int64
		cost int64
	}{
		{small, 100, now - 3600, 3_600_000},
		{big, 10000, now - 600, 30_000},
		{big + ".siginfo", 50, now - 600, -1},
	} {
		writeTestBlob(t, dir, b.path, make([]byte, b.size))
		insertBlobAt(t, db, "sstate", b.path, b.size, b.at)
		if b.cost >= 0 {
			setCosts(t, inv, b.path, ms(b.cost), sql.NullInt64{}, "", "")
		}
	}
	qt.used.Store(10150)

	freed, err := p.Evict(1)
	if err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if freed != 10050 {
		t.Errorf("freed = %d, want 10050 (the big group, sidecar included)", freed)
	}
	if _, err := os.Stat(filepath.Join(dir, small)); err != nil {
		t.Errorf("small expensive group was evicted: %v", err)
	}

	// With nothing cheaper left, the expensive group goes too.
	freed, err = p.Evict(1)
	if err != nil || freed != 100 {
		t.Errorf("second Evict = %d, %v; want 100, nil", freed, err)
	}
}

// newChain builds the policies of an --evict chain over fresh stores holding
// blobs, given as "kind/path" → size and hours since the last access.
func newChain(t *testing.T, chain string, quota int64, blobs map[string][2]int64) (*EvictionManager, *blobInventory) {
	t.Helper()
	inv, db := newTestInventory(t)
	stores := map[string]string{"downloads": t.TempDir(), "sstate": t.TempDir()}
	qt := &quotaTracker{limit: quota}
	now := time.Now().Unix()
	for name, b := range blobs {
		kind, path, _ := strings.Cut(name, "/")
		writeTestBlob(t, stores[kind], path, make([]byte, b[0]))
		insertBlobAt(t, db, kind, path, b[0], now-b[1]*3600)
		qt.used.Add(b[0])
	}
	m := &EvictionManager{log: slog.Default()}
	for _, spec := range strings.Split(chain, ",") {
		p, err := parseEvictionPolicy(spec, quota)
		if err != nil {
			t.Fatal(err)
		}
		p.inventory, p.stores, p.quota, p.log = inv, stores, qt, slog.Default()
		m.policies = append(m.policies, p)
	}
	return m, inv
}

func remaining(t *testing.T, inv *blobInventory) string {
	t.Helper()
	recs, err := inv.LRUCandidates(100)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range recs {
		names = append(names, r.Path)
	}
	return strings.Join(names, " ") // oldest first
}

func TestEvictionPolicyChains(t *testing.T) {
	blobs := map[string][2]int64{
		"downloads/d-old": {100, 5000},
		"downloads/d-mid": {200, 300},
		"downloads/d-new": {300, 1},
		"sstate/s-old":    {100, 6000},
		"sstate/s-new":    {100, 2},
	}
	for _, c := range []struct {
		name, chain  string
		needed       int64
		freed        int64
		wantInOldest string
	}{
		{"lru-downloads leaves sstate alone", "lru-downloads", 1000, 600, "s-old s-new"},
		{"max-age takes both kinds, only old ones", "max-age:100d", 1000, 200, "d-mid s-new d-new"},
		{"max-age stops once enough is free", "max-age:100d", 50, 100, "d-old d-mid s-new d-new"},
		{"max-age of one kind", "max-age-downloads:P100D", 1000, 100, "s-old d-mid s-new d-new"},
		{"max-size stops at the limit", "max-size-downloads:350", 1000, 300, "s-old s-new d-new"},
		{"max-size frees no more than needed", "max-size-downloads:350", 50, 100, "s-old d-mid s-new d-new"},
		{"max-size under the limit does nothing", "max-size-downloads:600", 1000, 0, "s-old d-old d-mid s-new d-new"},
		{"max-size as a share of the quota", "max-size-sstate:10%", 1000, 100, "d-old d-mid s-new d-new"},
		{"the chain falls through to the next policy", "max-age-downloads:100d,max-size-downloads:50%,weighted-lru-sstate", 200, 200, "d-mid s-new d-new"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, inv := newChain(t, c.chain, 1000, blobs)
			freed, err := m.TryFree(c.needed)
			if err != nil {
				t.Fatal(err)
			}
			if got := remaining(t, inv); freed != c.freed || got != c.wantInOldest {
				t.Errorf("freed %d, left %q; want %d, %q", freed, got, c.freed, c.wantInOldest)
			}
		})
	}
}

// TestMaxAgeKeepsGroupWithFreshMember: an old sidecar doesn't make its
// recently used archive old, and the two are never split.
func TestMaxAgeKeepsGroupWithFreshMember(t *testing.T) {
	archive := "sstate:foo::1:r0::14:aaaa_package.tgz"
	m, inv := newChain(t, "max-age-sstate:30d", 1000, map[string][2]int64{
		"sstate/" + archive:              {100, 1},
		"sstate/" + archive + ".siginfo": {10, 5000},
	})
	if freed, err := m.TryFree(1000); err != nil || freed != 0 {
		t.Errorf("TryFree = %d, %v; want 0, nil", freed, err)
	}
	if got := remaining(t, inv); got != archive+".siginfo "+archive {
		t.Errorf("left %q, want both files", got)
	}
}

// More undeletable blobs than one batch holds used to make Evict query and
// retry the same ones forever.
func TestEvictGivesUpWhenNothingCanBeRemoved(t *testing.T) {
	inv, db := newTestInventory(t)
	dir := t.TempDir()
	for i := range 60 {
		// A non-empty directory can't be removed, not even by root.
		name := fmt.Sprintf("stuck%02d", i)
		writeTestBlob(t, filepath.Join(dir, name), "f", nil)
		insertBlobAt(t, db, "downloads", name, 100, int64(i))
	}
	p := &LRUPolicy{inventory: inv, stores: map[string]string{"downloads": dir}, quota: &quotaTracker{}, log: slog.New(slog.DiscardHandler)}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if freed, err := p.Evict(100); freed != 0 || err == nil {
			t.Errorf("Evict = %d, %v; want 0 and an error", freed, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Evict is still running")
	}
}

// Entries of blobs deleted behind the server's back free nothing, but
// dropping them is progress: the blobs after them are still to be evicted.
func TestEvictContinuesPastExternallyDeletedBlobs(t *testing.T) {
	inv, db := newTestInventory(t)
	dir := t.TempDir()
	for i := range 60 {
		insertBlobAt(t, db, "downloads", fmt.Sprintf("gone%02d", i), 100, int64(i))
	}
	writeTestBlob(t, dir, "present", make([]byte, 100))
	insertBlobAt(t, db, "downloads", "present", 100, 1000)
	p := &LRUPolicy{inventory: inv, stores: map[string]string{"downloads": dir}, quota: &quotaTracker{}, log: slog.New(slog.DiscardHandler)}

	if freed, err := p.Evict(100); freed != 100 || err != nil {
		t.Errorf("Evict = %d, %v; want 100, nil", freed, err)
	}
}
