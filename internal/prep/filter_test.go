package prep

import (
	"strconv"
	"strings"
	"testing"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"go.sum", "go.sum", true},
		{"go.sum", "tools/go.sum", true},
		{"go.sum", "go.sum.txt", false},
		{"*.lock", "yarn.lock", true},
		{"*.lock", "rust/Cargo.lock", true},
		{"*.lock", "lock.go", false},
		{"vendor/", "vendor/a/b.go", true},
		{"vendor/", "pkg/vendor/x.go", true},
		{"vendor/", "vendor", false}, // ディレクトリ指定はファイルには一致しない
		{"vendor/", "vendored/x.go", false},
		{"drizzle/", "drizzle/meta/0001_snapshot.json", true},
		{"src/paraglide/", "src/paraglide/messages.js", true},
		{"src/paraglide/", "web/src/paraglide/messages.js", false}, // 途中に / があればルートから
		{"/build", "build/out.js", true},
		{"/build", "x/build/out.js", false},
		{"gen", "internal/gen/a.go", true}, // / なしはディレクトリ名にも一致する
		{"", "a.go", false},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestRender(t *testing.T) {
	files, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	want := `=== main.go (変更) ===
@@ -1,3 +1,5 @@
     1  package main
       -import "fmt"
     2 +import (
     3 +	"fmt"
     4 +)
` + "     5  \n" + `@@ -10,2 +11,3 @@ func main() {
    11  	fmt.Println("a")
    12 ++++ looks like a header but is an added line
    13  }

`
	if got := Render(files[0]); got != want {
		t.Errorf("Render(main.go) =\n%s\nwant\n%s", got, want)
	}
	if got := Render(files[1]); got != "=== old.txt (削除: 1 行) ===\n\n" {
		t.Errorf("Render(old.txt) = %q", got)
	}
	if got := Render(files[2]); !strings.HasPrefix(got, "=== new.txt (追加) ===\n") {
		t.Errorf("Render(new.txt) = %q", got)
	}
}

func TestRenderRename(t *testing.T) {
	files, err := Parse("diff --git a/a.go b/b.go\nsimilarity index 100%\nrename from a.go\nrename to b.go\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := Render(files[0]); got != "=== b.go (名前変更: a.go から) ===\n\n" {
		t.Errorf("Render = %q", got)
	}
}

func TestPrepareExcludes(t *testing.T) {
	files, err := Parse(sample + `diff --git a/go.sum b/go.sum
--- a/go.sum
+++ b/go.sum
@@ -1 +1 @@
-x v1
+x v2
`)
	if err != nil {
		t.Fatal(err)
	}
	got := Prepare(files, Options{})
	if paths := pathsOf(got.Files); paths != "main.go old.txt new.txt" {
		t.Errorf("files = %s", paths)
	}
	want := []Skipped{
		{Path: "img.png", Reason: SkipBinary},
		{Path: "go.sum", Reason: SkipExcluded, Pattern: "go.sum"},
	}
	if len(got.Skipped) != len(want) {
		t.Fatalf("skipped = %+v", got.Skipped)
	}
	for i := range want {
		if got.Skipped[i] != want[i] {
			t.Errorf("skipped[%d] = %+v, want %+v", i, got.Skipped[i], want[i])
		}
	}
	if strings.Contains(got.Text, "go.sum") || !strings.Contains(got.Text, "=== new.txt (追加) ===") {
		t.Errorf("text = %s", got.Text)
	}

	// 空のスライスなら何も除外しない
	if got := Prepare(files, Options{Exclude: []string{}}); len(got.Files) != 4 {
		t.Errorf("with no exclude: files = %s", pathsOf(got.Files))
	}
}

func TestPrepareExcludesRenamedFromExcludedPath(t *testing.T) {
	files, err := Parse("diff --git a/vendor/x.go b/x.go\nsimilarity index 100%\nrename from vendor/x.go\nrename to x.go\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := Prepare(files, Options{Exclude: []string{"vendor/"}}); len(got.Files) != 0 || got.Skipped[0].Pattern != "vendor/" {
		t.Errorf("got %+v", got)
	}
}

func TestPrepareLimits(t *testing.T) {
	big := diffOf("big.go", 100)
	small := diffOf("small.go", 1)
	files, err := Parse(diffOf("a.go", 1) + big + small)
	if err != nil {
		t.Fatal(err)
	}
	sizeA := len(Render(files[0]))
	sizeSmall := len(Render(files[2]))

	// big.go は入らないが、その後ろの small.go は入る
	got := Prepare(files, Options{MaxBytes: sizeA + sizeSmall})
	if paths := pathsOf(got.Files); paths != "a.go small.go" {
		t.Errorf("files = %s", paths)
	}
	if len(got.Skipped) != 1 || got.Skipped[0] != (Skipped{Path: "big.go", Reason: SkipLimit}) {
		t.Errorf("skipped = %+v", got.Skipped)
	}
	if len(got.Text) != sizeA+sizeSmall {
		t.Errorf("len(text) = %d", len(got.Text))
	}

	got = Prepare(files, Options{MaxFiles: 1})
	if paths := pathsOf(got.Files); paths != "a.go" || len(got.Skipped) != 2 {
		t.Errorf("files = %s, skipped = %+v", paths, got.Skipped)
	}
}

func diffOf(name string, lines int) string {
	var b strings.Builder
	b.WriteString("diff --git a/" + name + " b/" + name + "\nnew file mode 100644\n--- /dev/null\n+++ b/" + name + "\n")
	b.WriteString("@@ -0,0 +1," + strconv.Itoa(lines) + " @@\n")
	for range lines {
		b.WriteString("+line\n")
	}
	return b.String()
}

func pathsOf(files []File) string {
	var ps []string
	for _, f := range files {
		ps = append(ps, f.Path())
	}
	return strings.Join(ps, " ")
}

func TestParseIgnoreAndExcluded(t *testing.T) {
	pats := append(append([]string{}, DefaultExclude...), ParseIgnore([]byte("# comment\n\n  dist/  \n!go.sum\r\n*.gen.ts\n!keep.gen.ts\n"))...)
	cases := map[string]string{ // path -> 決め手のパターン（"" なら除外しない）
		"go.sum":        "",
		"yarn.lock":     "*.lock",
		"dist/a.js":     "dist/",
		"api.gen.ts":    "*.gen.ts",
		"keep.gen.ts":   "",
		"package.json":  "",
		"vendor/x/a.go": "",
	}
	for p, want := range cases {
		got, ok := Excluded(pats, p)
		if got != want || ok != (want != "") {
			t.Errorf("Excluded(%q) = %q, %v; want %q", p, got, ok, want)
		}
	}
}
