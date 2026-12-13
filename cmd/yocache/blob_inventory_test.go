package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func newTestInventory(t *testing.T) (*blobInventory, *sql.DB) {
	t.Helper()
	db, err := openOperationalDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openOperationalDB: %v", err)
	}
	if err := migrateDB(db); err != nil {
		db.Close()
		t.Fatalf("migrateDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return openBlobInventory(db), db
}

// insertBlobAt inserts a blob with explicit timestamps, bypassing Upsert's
// time.Now() so tests can control LRU ordering without sleeping. checksum is
// still derived the way Upsert derives it, so sstate rows that share a real
// checksum (e.g. an archive plus its .siginfo sidecar) dedup the same way
// they would via the real write path.
func insertBlobAt(t *testing.T, db *sql.DB, kind, path string, size, ts int64) {
	t.Helper()
	_, err := db.Exec(
		`INSERT INTO blobs (kind, path, size, added_at, accessed_at, checksum) VALUES (?, ?, ?, ?, ?, ?)`,
		kind, path, size, ts, ts, groupChecksum(kind, path),
	)
	if err != nil {
		t.Fatalf("insertBlobAt(%s/%s): %v", kind, path, err)
	}
}

func queryBlobRow(t *testing.T, db *sql.DB, kind, path string) (size, addedAt, accessedAt int64, found bool) {
	t.Helper()
	err := db.QueryRow(
		`SELECT size, added_at, accessed_at FROM blobs WHERE kind = ? AND path = ?`,
		kind, path,
	).Scan(&size, &addedAt, &accessedAt)
	if err == sql.ErrNoRows {
		return 0, 0, 0, false
	}
	if err != nil {
		t.Fatalf("queryBlobRow(%s/%s): %v", kind, path, err)
	}
	return size, addedAt, accessedAt, true
}

func TestBlobInventoryUpsertNew(t *testing.T) {
	inv, db := newTestInventory(t)

	if err := inv.Upsert("downloads", "foo.tar.gz", 1234, "", -1, -1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	size, addedAt, accessedAt, found := queryBlobRow(t, db, "downloads", "foo.tar.gz")
	if !found {
		t.Fatal("blob not found after Upsert")
	}
	if size != 1234 {
		t.Errorf("size = %d, want 1234", size)
	}
	if addedAt == 0 || accessedAt == 0 {
		t.Errorf("timestamps not set: added_at=%d accessed_at=%d", addedAt, accessedAt)
	}
	if addedAt != accessedAt {
		t.Errorf("added_at (%d) != accessed_at (%d) on first insert", addedAt, accessedAt)
	}
}

func TestBlobInventoryUpsertReplace(t *testing.T) {
	inv, db := newTestInventory(t)

	// Seed an old record with a known added_at.
	insertBlobAt(t, db, "sstate", "task.tgz", 100, 1000)

	// Upsert with a new size — simulates a VCS tarball that grew.
	if err := inv.Upsert("sstate", "task.tgz", 200, "", -1, -1); err != nil {
		t.Fatalf("Upsert replace: %v", err)
	}

	size, addedAt, _, found := queryBlobRow(t, db, "sstate", "task.tgz")
	if !found {
		t.Fatal("blob not found after replace Upsert")
	}
	if size != 200 {
		t.Errorf("size = %d, want 200 after replace", size)
	}
	// added_at must not change — it marks first-ever introduction to the store.
	if addedAt != 1000 {
		t.Errorf("added_at = %d, want 1000 (must be preserved on replace)", addedAt)
	}
}

func TestBlobInventoryRemove(t *testing.T) {
	inv, db := newTestInventory(t)

	insertBlobAt(t, db, "sstate", "gone.tgz", 64, 1000)

	if err := inv.Remove("sstate", "gone.tgz"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	_, _, _, found := queryBlobRow(t, db, "sstate", "gone.tgz")
	if found {
		t.Error("blob still present after Remove")
	}
}

func TestBlobInventoryLRUCandidatesOrdering(t *testing.T) {
	inv, db := newTestInventory(t)

	// Three blobs accessed at t=300, t=100, t=200 — LRU order should be B, C, A.
	insertBlobAt(t, db, "downloads", "a.tar.gz", 10, 300)
	insertBlobAt(t, db, "downloads", "b.tar.gz", 20, 100)
	insertBlobAt(t, db, "downloads", "c.tar.gz", 30, 200)

	cands, err := inv.LRUCandidates(10)
	if err != nil {
		t.Fatalf("LRUCandidates: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("got %d candidates, want 3", len(cands))
	}
	if cands[0].Path != "b.tar.gz" || cands[1].Path != "c.tar.gz" || cands[2].Path != "a.tar.gz" {
		t.Errorf("LRU order = %v %v %v, want b c a",
			cands[0].Path, cands[1].Path, cands[2].Path)
	}
	if cands[0].Size != 20 {
		t.Errorf("cands[0].Size = %d, want 20", cands[0].Size)
	}
}

func TestBlobInventoryLRUCandidatesLimit(t *testing.T) {
	inv, db := newTestInventory(t)

	for i := int64(0); i < 5; i++ {
		insertBlobAt(t, db, "sstate", filepath.Join("x", string(rune('a'+i))), 1, i)
	}

	cands, err := inv.LRUCandidates(3)
	if err != nil {
		t.Fatalf("LRUCandidates: %v", err)
	}
	if len(cands) != 3 {
		t.Errorf("got %d candidates, want 3 (limit respected)", len(cands))
	}
}

func TestBlobInventoryLRUCandidatesByKind(t *testing.T) {
	inv, db := newTestInventory(t)

	// Interleaved kinds; sstate order by access time should be s-old then s-new,
	// downloads entries must never appear.
	insertBlobAt(t, db, "downloads", "d-old.tar.gz", 10, 100)
	insertBlobAt(t, db, "sstate", "s-old.tgz", 20, 200)
	insertBlobAt(t, db, "downloads", "d-new.tar.gz", 30, 300)
	insertBlobAt(t, db, "sstate", "s-new.tgz", 40, 400)

	cands, err := inv.LRUCandidatesByKind("sstate", 10)
	if err != nil {
		t.Fatalf("LRUCandidatesByKind: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("got %d candidates, want 2", len(cands))
	}
	if cands[0].Path != "s-old.tgz" || cands[1].Path != "s-new.tgz" {
		t.Errorf("LRU order = %v %v, want s-old s-new", cands[0].Path, cands[1].Path)
	}
	for _, c := range cands {
		if c.Kind != "sstate" {
			t.Errorf("candidate kind = %q, want sstate", c.Kind)
		}
	}
}

func TestBlobInventoryLRUGroupCandidatesGroupsSstateSiblings(t *testing.T) {
	const ninja = "37/00/sstate:ninja-native::1.13.2:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst"
	// Unsigned sstate is an archive plus its .siginfo; signed sstate adds a
	// .sig. Either way all of them form one group.
	for _, signed := range []bool{false, true} {
		name := "unsigned"
		if signed {
			name = "signed"
		}
		t.Run(name, func(t *testing.T) {
			inv, db := newTestInventory(t)

			// An archive and its sidecars share one checksum. The siginfo is
			// old (accessed_at=50) but the archive is much newer
			// (accessed_at=200) — the group's effective LRU order must follow
			// the most recently accessed member, not the oldest, so a cold
			// sidecar never drags a hot archive out.
			insertBlobAt(t, db, "sstate", ninja, 1000, 200)
			insertBlobAt(t, db, "sstate", ninja+".siginfo", 20, 50)
			wantMembers, wantSize := 2, int64(1020)
			if signed {
				insertBlobAt(t, db, "sstate", ninja+".sig", 5, 60)
				wantMembers, wantSize = 3, 1025
			}
			// An unrelated, older singleton group.
			insertBlobAt(t, db, "sstate",
				"3a/38/sstate:perl:x86-64-v3-poky-linux:5.42.0:r0:x86-64-v3:14:3a387d44c6d044b39daa846af139bb9f0996e654cff18677c6fac53f03312469_package_qa.tar.zst",
				2000, 100)

			groups, err := inv.LRUGroupCandidatesByKind("sstate", 10)
			if err != nil {
				t.Fatalf("LRUGroupCandidatesByKind: %v", err)
			}
			if len(groups) != 2 {
				t.Fatalf("got %d groups, want 2", len(groups))
			}
			// The perl singleton (accessed_at=100) is older than the ninja
			// group's most-recent member (accessed_at=200), so it's the first
			// eviction candidate.
			if len(groups[0].Members) != 1 || groups[0].Size != 2000 {
				t.Errorf("groups[0] = %+v, want a 1-member/2000-byte perl singleton", groups[0])
			}
			if len(groups[1].Members) != wantMembers || groups[1].Size != wantSize {
				t.Errorf("groups[1] = %+v, want a %d-member/%d-byte ninja group", groups[1], wantMembers, wantSize)
			}
		})
	}
}

func TestBlobInventoryLRUGroupCandidatesDownloadsAreSingletons(t *testing.T) {
	inv, db := newTestInventory(t)

	insertBlobAt(t, db, "downloads", "a.tar.gz", 10, 100)
	insertBlobAt(t, db, "downloads", "b.tar.gz", 20, 200)

	groups, err := inv.LRUGroupCandidates(10)
	if err != nil {
		t.Fatalf("LRUGroupCandidates: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2 (downloads never group with each other)", len(groups))
	}
	for _, g := range groups {
		if len(g.Members) != 1 {
			t.Errorf("group %+v has %d members, want 1", g, len(g.Members))
		}
	}
}

func TestBlobInventoryRetrofit(t *testing.T) {
	inv, db := newTestInventory(t)
	dir := t.TempDir()

	// Write two real files.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "world.txt"), []byte("world!"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Dot-prefixed staging file must be skipped.
	if err := os.WriteFile(filepath.Join(dir, ".staging"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := inv.Retrofit(map[string]string{"downloads": dir}); err != nil {
		t.Fatalf("Retrofit: %v", err)
	}

	// Both real files seeded.
	if _, _, _, found := queryBlobRow(t, db, "downloads", "hello.txt"); !found {
		t.Error("hello.txt not seeded")
	}
	if _, _, _, found := queryBlobRow(t, db, "downloads", filepath.Join("sub", "world.txt")); !found {
		t.Error("sub/world.txt not seeded")
	}
	// Dot file skipped.
	if _, _, _, found := queryBlobRow(t, db, "downloads", ".staging"); found {
		t.Error(".staging was seeded but should be skipped")
	}
}

// TestMigrationBackfillsSstateChecksum confirms migration 0004's backfill
// UPDATE (pure SQL) agrees with sstateChecksum (Go) on rows that predate the
// checksum column — the case a fresh-DB test can't exercise, since goose
// applies every migration in one shot before any row exists to backfill. It
// stops short of migration 4, seeds rows the way they'd have looked before
// the column existed, then applies just that migration and checks the result.
func TestMigrationBackfillsSstateChecksum(t *testing.T) {
	paths := []string{
		"37/00/sstate:ninja-native::1.13.2:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst",
		"37/00/sstate:ninja-native::1.13.2:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst.siginfo",
		"sstate:curl::8.19.0:r0::14:372038f5e66ef6eaf2d5f847a0f07ace84cd0e69ab59ba61d30993a5bfda910c_patch.tar.zst",
	}

	db, err := openOperationalDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openOperationalDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	if err := goose.UpTo(db, "migrations", 3); err != nil {
		t.Fatalf("UpTo(3): %v", err)
	}

	for i, p := range paths {
		if _, err := db.Exec(
			`INSERT INTO blobs (kind, path, size, added_at, accessed_at) VALUES (?, ?, ?, ?, ?)`,
			"sstate", p, 100, 1000, 1000+int64(i),
		); err != nil {
			t.Fatalf("seed pre-existing row %q: %v", p, err)
		}
	}

	if err := goose.UpTo(db, "migrations", 4); err != nil {
		t.Fatalf("UpTo(4): %v", err)
	}

	for _, p := range paths {
		var checksum sql.NullString
		if err := db.QueryRow(`SELECT checksum FROM blobs WHERE path = ?`, p).Scan(&checksum); err != nil {
			t.Fatalf("query checksum for %q: %v", p, err)
		}
		want := sstateChecksum(p)
		if !checksum.Valid || checksum.String != want {
			t.Errorf("backfilled checksum for %q = %+v, want %q", p, checksum, want)
		}
	}
}

func TestBlobInventoryRetrofitSkipsExisting(t *testing.T) {
	inv, db := newTestInventory(t)
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "blob.tgz"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-seed with a known accessed_at so we can verify Retrofit didn't touch it.
	insertBlobAt(t, db, "sstate", "blob.tgz", 999, 42)

	if err := inv.Retrofit(map[string]string{"sstate": dir}); err != nil {
		t.Fatalf("Retrofit: %v", err)
	}

	size, _, accessedAt, _ := queryBlobRow(t, db, "sstate", "blob.tgz")
	if size != 999 || accessedAt != 42 {
		t.Errorf("Retrofit overwrote existing record: size=%d accessedAt=%d, want 999/42", size, accessedAt)
	}
}

func TestBlobInventoryReconcile(t *testing.T) {
	inv, db := newTestInventory(t)
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "present.txt"), []byte("here"), 0o644); err != nil {
		t.Fatal(err)
	}
	insertBlobAt(t, db, "downloads", "present.txt", 4, 1)
	insertBlobAt(t, db, "downloads", "gone.txt", 5, 2) // no backing file

	removed, err := inv.Reconcile(map[string]string{"downloads": dir})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}

	if _, _, _, found := queryBlobRow(t, db, "downloads", "present.txt"); !found {
		t.Error("present.txt row was removed but its file exists")
	}
	if _, _, _, found := queryBlobRow(t, db, "downloads", "gone.txt"); found {
		t.Error("gone.txt row survived Reconcile despite no backing file")
	}
}

func TestBlobInventoryReconcileNoop(t *testing.T) {
	inv, db := newTestInventory(t)
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	insertBlobAt(t, db, "downloads", "a.txt", 1, 1)

	removed, err := inv.Reconcile(map[string]string{"downloads": dir})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0 when every row has a backing file", removed)
	}
}

func recipeBuildMS(t *testing.T, db *sql.DB, pn, build string) int64 {
	t.Helper()
	var ms int64
	err := db.QueryRow(`SELECT build_ms FROM recipe_builds WHERE pn = ? AND buildname = ?`, pn, build).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return -1
	}
	if err != nil {
		t.Fatalf("query recipe_builds %s/%s: %v", pn, build, err)
	}
	return ms
}

// TestUpsertKeepsRecipeBuildTotals checks the running total a build spent on
// a recipe: every archive adds its build_ms once; sidecars (which repeat
// their archive's), re-uploads of a stored path and blobs without a build
// name or build_ms add nothing; builds and recipes are kept apart.
func TestUpsertKeepsRecipeBuildTotals(t *testing.T) {
	inv, db := newTestInventory(t)
	const sysroot = "aa/bb/sstate:zlib-native::1.3:r0::14:aaaa_populate_sysroot.tar.zst"
	const lic = "cc/dd/sstate:zlib-native::1.3:r0::14:cccc_populate_lic.tar.zst"
	for _, u := range []struct {
		path, build    string
		buildMS, rebMS int64
	}{
		{sysroot, "b1", 900, 3456},
		{sysroot + ".siginfo", "b1", 900, -1},
		{sysroot + ".sig", "b1", 900, -1},
		{lic, "b1", 2500, -1},
		{lic, "b1", 2500, -1}, // stored again: no second credit
		{"ee/ff/sstate:quilt-native::0.67:r0::14:eeee_populate_sysroot.tar.zst", "b1", 70, -1},
		{"ee/ff/sstate:zlib-native::1.3:r0::14:ffff_populate_sysroot.tar.zst", "b2", 1000, -1},
		{"ab/cd/sstate:zlib-native::1.3:r0::14:abcd_package.tar.zst", "", 500, -1},
		{"ab/ce/sstate:zlib-native::1.3:r0::14:abce_package.tar.zst", "b1", -1, -1},
	} {
		if err := inv.Upsert("sstate", u.path, 10, u.build, u.buildMS, u.rebMS); err != nil {
			t.Fatalf("Upsert %s: %v", u.path, err)
		}
	}
	for _, c := range []struct {
		pn, build string
		want      int64
	}{
		{"zlib-native", "b1", 900 + 2500},
		{"quilt-native", "b1", 70},
		{"zlib-native", "b2", 1000},
	} {
		if got := recipeBuildMS(t, db, c.pn, c.build); got != c.want {
			t.Errorf("recipe_builds %s/%s = %d, want %d", c.pn, c.build, got, c.want)
		}
	}
	var pn sql.NullString
	if err := db.QueryRow(`SELECT pn FROM blobs WHERE path = ?`, sysroot+".siginfo").Scan(&pn); err != nil {
		t.Fatal(err)
	}
	if pn.String != "zlib-native" {
		t.Errorf("sidecar pn = %+v, want zlib-native", pn)
	}
}

// TestPruneRecipeBuilds checks a total outlives evictions of some of its
// archives and goes only once none of them is left.
func TestPruneRecipeBuilds(t *testing.T) {
	inv, db := newTestInventory(t)
	a := "aa/bb/sstate:zlib-native::1.3:r0::14:aaaa_populate_sysroot.tar.zst"
	b := "cc/dd/sstate:zlib-native::1.3:r0::14:cccc_package.tar.zst"
	for _, p := range []string{a, b} {
		if err := inv.Upsert("sstate", p, 10, "b1", 100, -1); err != nil {
			t.Fatal(err)
		}
	}
	prune := func() {
		t.Helper()
		if _, err := inv.PruneRecipeBuilds(); err != nil {
			t.Fatal(err)
		}
	}
	if err := inv.Remove("sstate", a); err != nil {
		t.Fatal(err)
	}
	prune()
	if got := recipeBuildMS(t, db, "zlib-native", "b1"); got != 200 {
		t.Errorf("after evicting one archive: total = %d, want 200 (kept whole)", got)
	}
	if err := inv.Remove("sstate", b); err != nil {
		t.Fatal(err)
	}
	prune()
	if got := recipeBuildMS(t, db, "zlib-native", "b1"); got != -1 {
		t.Errorf("after evicting all: total = %d, want row gone", got)
	}
}

// TestMigrationBackfillsRecipeBuilds is TestMigrationBackfillsSstateChecksum
// for migration 7: pn from the file name, agreeing with sstatePN, and the
// per-recipe totals from archives only.
func TestMigrationBackfillsRecipeBuilds(t *testing.T) {
	db, err := openOperationalDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openOperationalDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	if err := goose.UpTo(db, "migrations", 6); err != nil {
		t.Fatalf("UpTo(6): %v", err)
	}
	rows := []struct {
		kind, path, build string
		ms                sql.NullInt64
	}{
		{"sstate", "37/00/sstate:ninja-native::1.13.2:r0::14:3700_compile.tar.zst", "b1", sql.NullInt64{Int64: 400, Valid: true}},
		{"sstate", "37/00/sstate:ninja-native::1.13.2:r0::14:3700_compile.tar.zst.siginfo", "b1", sql.NullInt64{Int64: 400, Valid: true}},
		{"sstate", "37/01/sstate:ninja-native::1.13.2:r0::14:3701_populate_lic.tar.zst", "b1", sql.NullInt64{Int64: 30, Valid: true}},
		{"sstate", "sstate:curl::8.19.0:r0::14:3720_patch.tar.zst", "", sql.NullInt64{}},
		{"downloads", "curl-8.19.0.tar.xz", "", sql.NullInt64{}},
	}
	for _, r := range rows {
		var bn sql.NullString
		if r.build != "" {
			bn = sql.NullString{String: r.build, Valid: true}
		}
		if _, err := db.Exec(`INSERT INTO blobs (kind, path, size, added_at, accessed_at, buildname, build_ms)
			VALUES (?, ?, 1, 1, 1, ?, ?)`, r.kind, r.path, bn, r.ms); err != nil {
			t.Fatalf("seed %q: %v", r.path, err)
		}
	}
	if err := goose.UpTo(db, "migrations", 7); err != nil {
		t.Fatalf("UpTo(7): %v", err)
	}
	for _, r := range rows {
		var pn sql.NullString
		if err := db.QueryRow(`SELECT pn FROM blobs WHERE path = ?`, r.path).Scan(&pn); err != nil {
			t.Fatal(err)
		}
		want := sql.NullString{}
		if r.kind == "sstate" {
			want = sql.NullString{String: sstatePN(r.path), Valid: true}
		}
		if pn != want {
			t.Errorf("backfilled pn for %q = %+v, want %+v", r.path, pn, want)
		}
	}
	if got := recipeBuildMS(t, db, "ninja-native", "b1"); got != 430 {
		t.Errorf("backfilled ninja-native/b1 = %d, want 430 (archives only)", got)
	}
}
