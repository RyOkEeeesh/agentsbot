package prep

import (
	"strings"
	"testing"
)

// pnpm 10 以降の形（"---" で区切った複数のドキュメント、lockfileVersion 9）。
const pnpmBase = `---
lockfileVersion: '9.0'

importers:

  .:
    packageManagerDependencies:
      pnpm:
        specifier: 12.25.1
        version: 12.25.1

packages:

  pnpm@12.25.1:
    resolution: {integrity: sha512-pnpm}

---
lockfileVersion: '9.0'

importers:

  .:
    dependencies:
      '@scope/kept':
        specifier: ^1.0.0
        version: 1.0.0(react@19.0.0)
      drizzle-orm:
        specifier: ^0.33.0
        version: 0.33.0
    devDependencies:
      lodash:
        specifier: ^4.17.21
        version: 4.17.21

packages:

  '@scope/kept@1.0.0':
    resolution: {integrity: sha512-kept}

  drizzle-orm@0.33.0:
    resolution: {integrity: sha512-d33}

  lodash@4.17.21:
    resolution: {integrity: sha512-lodash}

  tslib@2.6.0:
    resolution: {integrity: sha512-tslib}

snapshots:

  drizzle-orm@0.33.0: {}
`

func TestParsePnpm(t *testing.T) {
	lf, err := ParseLock("web/pnpm-lock.yaml", []byte(pnpmBase))
	if err != nil {
		t.Fatal(err)
	}
	if len(lf.Packages) != 5 {
		t.Errorf("packages = %v", lf.Packages)
	}
	if lf.Packages["@scope/kept"]["1.0.0"] != "{integrity: sha512-kept}" {
		t.Errorf("@scope/kept = %v", lf.Packages["@scope/kept"])
	}
	for _, n := range []string{"pnpm", "@scope/kept", "drizzle-orm", "lodash"} {
		if !lf.Direct[n] {
			t.Errorf("%s should be direct", n)
		}
	}
	if lf.Direct["tslib"] || lf.Direct["specifier"] {
		t.Errorf("direct = %v", lf.Direct)
	}
}

func TestSplitPnpmKey(t *testing.T) {
	cases := map[string][2]string{
		"@scope/name@1.2.3":            {"@scope/name", "1.2.3"},
		"name@1.2.3(react@19.0.0)":     {"name", "1.2.3"},
		"/name@1.2.3":                  {"name", "1.2.3"}, // lockfileVersion 6
		"/@scope/name@1.2.3(a@1)(b@2)": {"@scope/name", "1.2.3"},
	}
	for key, want := range cases {
		n, v, ok := splitPnpmKey(key)
		if !ok || n != want[0] || v != want[1] {
			t.Errorf("splitPnpmKey(%q) = %q %q %v", key, n, v, ok)
		}
	}
	if _, _, ok := splitPnpmKey("@scope/name"); ok {
		t.Error("key without version should fail")
	}
}

func TestDiffLockPnpm(t *testing.T) {
	head := strings.NewReplacer(
		"drizzle-orm@0.33.0", "drizzle-orm@0.36.1",
		"version: 0.33.0", "version: 0.36.1",
		"sha512-d33", "sha512-d36",
		"  lodash@4.17.21:\n    resolution: {integrity: sha512-lodash}\n", "",
		"      lodash:\n        specifier: ^4.17.21\n        version: 4.17.21\n", "",
		"sha512-tslib", "sha512-EVIL",
		"  tslib@2.6.0:", "  zod@3.23.8:\n    resolution: {integrity: sha512-zod}\n\n  tslib@2.6.0:",
	).Replace(pnpmBase)

	b, err := ParseLock("pnpm-lock.yaml", []byte(pnpmBase))
	if err != nil {
		t.Fatal(err)
	}
	h, err := ParseLock("pnpm-lock.yaml", []byte(head))
	if err != nil {
		t.Fatal(err)
	}
	got := RenderDeps("pnpm-lock.yaml", DiffLock(b, h), DefaultMaxDepLines)
	want := `=== pnpm-lock.yaml (依存の変更: 追加 1・更新 1・削除 1・⚠ 中身だけ変更 1) ===
⚠ バージョンは同じまま中身（integrity / ハッシュ）が変わった:
- tslib 2.6.0
追加:
- zod 3.23.8
更新:
- drizzle-orm 0.33.0 → 0.36.1（直接）
削除:
- lodash 4.17.21（直接）

`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestDiffLockGoSum(t *testing.T) {
	base := `golang.org/x/text v0.14.0 h1:old
golang.org/x/text v0.14.0/go.mod h1:x
example.com/gone v1.0.0 h1:gone
`
	head := `golang.org/x/text v0.21.0 h1:new
golang.org/x/text v0.21.0/go.mod h1:y
example.com/onlymod v1.0.0/go.mod h1:z
`
	b, err := ParseLock("go.sum", []byte(base))
	if err != nil {
		t.Fatal(err)
	}
	h, err := ParseLock("go.sum", []byte(head))
	if err != nil {
		t.Fatal(err)
	}
	got := DiffLock(b, h)
	if len(got) != 2 ||
		got[0].Kind != DepRemoved || got[0].Name != "example.com/gone" ||
		got[1].Kind != DepUpdated || got[1].From[0] != "v0.14.0" || got[1].To[0] != "v0.21.0" {
		t.Errorf("changes = %+v", got)
	}
	if _, err := ParseLock("go.sum", []byte("broken line\n")); err == nil {
		t.Error("expected error for broken go.sum")
	}
}

func TestDiffLockFromEmpty(t *testing.T) {
	empty, _ := ParseLock("go.sum", nil)
	h, _ := ParseLock("go.sum", []byte("a v1 h1:a\na v2 h1:b\n"))
	got := DiffLock(empty, h)
	if len(got) != 1 || got[0].Kind != DepAdded || strings.Join(got[0].To, ",") != "v1,v2" {
		t.Errorf("changes = %+v", got)
	}
	if got := RenderDeps("go.sum", got, 10); !strings.Contains(got, "- a v1, v2\n") {
		t.Errorf("render = %s", got)
	}
}

func TestRenderDepsLimit(t *testing.T) {
	changes := []DepChange{
		{Kind: DepTampered, Name: "t1", To: []string{"1"}},
		{Kind: DepTampered, Name: "t2", To: []string{"1"}},
		{Kind: DepAdded, Name: "a1", To: []string{"1"}},
		{Kind: DepAdded, Name: "a2", To: []string{"1"}},
		{Kind: DepRemoved, Name: "r1", From: []string{"1"}},
	}
	got := RenderDeps("go.sum", changes, 1)
	// 中身だけ変わったものは上限を超えても全部載る
	if !strings.Contains(got, "- t1 1\n- t2 1\n") || strings.Contains(got, "a1") || !strings.Contains(got, "- ほか 3 件\n") {
		t.Errorf("render = %s", got)
	}
}

func TestRenderDepsUpdatedSides(t *testing.T) {
	if got := renderDep(DepChange{Kind: DepUpdated, Name: "x", To: []string{"2"}}); got != "- x +2\n" {
		t.Errorf("got %q", got)
	}
	if got := renderDep(DepChange{Kind: DepUpdated, Name: "x", From: []string{"1"}}); got != "- x -1\n" {
		t.Errorf("got %q", got)
	}
}
