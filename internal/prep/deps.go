package prep

import (
	"bufio"
	"bytes"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// Lockfile は lock ファイルから読んだ依存の一覧。
type Lockfile struct {
	// Packages はパッケージ名 → バージョン → 中身の指紋（integrity やハッシュ）。
	Packages map[string]map[string]string
	// Direct は直接の依存の名前（分からない形式では空）。
	Direct map[string]bool
}

// LockSupported は依存の変更を要約できる lock ファイルかを返す。
func LockSupported(p string) bool {
	switch path.Base(p) {
	case "pnpm-lock.yaml", "go.sum":
		return true
	}
	return false
}

// ParseLock は lock ファイルを読む。data が空なら空の一覧を返す（追加・削除されたファイル用）。
func ParseLock(p string, data []byte) (Lockfile, error) {
	lf := Lockfile{Packages: map[string]map[string]string{}, Direct: map[string]bool{}}
	switch path.Base(p) {
	case "pnpm-lock.yaml":
		return lf, parsePnpm(data, &lf)
	case "go.sum":
		return lf, parseGoSum(data, &lf)
	}
	return lf, fmt.Errorf("unsupported lock file: %s", p)
}

func (lf *Lockfile) add(name, version, fingerprint string) {
	if lf.Packages[name] == nil {
		lf.Packages[name] = map[string]string{}
	}
	lf.Packages[name][version] = fingerprint
}

// parsePnpm は pnpm-lock.yaml（lockfileVersion 6〜9）を行単位で読む。
// pnpm の出力は形が決まっているので YAML としては解析せず、次の 2 つだけを拾う。
//
//   - packages: の下の "  'name@version':" と "    resolution: {...}"
//   - importers: の下の "      name:"（dependencies などの直下 = 直接の依存）
//
// pnpm 10 以降は "---" で区切ったドキュメントが複数あるので、どれの packages: も読む。
func parsePnpm(data []byte, lf *Lockfile) error {
	var section, curName, curVersion string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \r")
		if line == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			section = strings.TrimSuffix(line, ":")
			curName = ""
			continue
		}
		switch section {
		case "packages":
			if indent == 2 && strings.HasSuffix(line, ":") {
				key := unquoteYAML(strings.TrimSuffix(strings.TrimSpace(line), ":"))
				name, version, ok := splitPnpmKey(key)
				if !ok {
					return fmt.Errorf("pnpm-lock.yaml: bad package key %q", key)
				}
				curName, curVersion = name, version
				lf.add(name, version, "")
			} else if indent == 4 && curName != "" && strings.HasPrefix(line, "    resolution:") {
				lf.add(curName, curVersion, strings.TrimSpace(strings.TrimPrefix(line, "    resolution:")))
			}
		case "importers":
			// "  .:" → "    dependencies:" → "      name:"
			if indent == 6 && strings.HasSuffix(line, ":") {
				lf.Direct[unquoteYAML(strings.TrimSuffix(strings.TrimSpace(line), ":"))] = true
			}
		}
	}
	return sc.Err()
}

// splitPnpmKey は "@scope/name@1.2.3" / "name@1.2.3(peer@1)" / "/name@1.2.3"（v6）を名前とバージョンに分ける。
func splitPnpmKey(key string) (name, version string, ok bool) {
	key = strings.TrimPrefix(key, "/")
	if i := strings.IndexByte(key, '('); i >= 0 {
		key = key[:i]
	}
	at := strings.LastIndexByte(key, '@')
	if at <= 0 {
		return "", "", false
	}
	return key[:at], key[at+1:], true
}

func unquoteYAML(s string) string {
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// parseGoSum は go.sum を読む。"/go.mod" の行は依存グラフ用なので、モジュール本体の行だけを拾う。
func parseGoSum(data []byte, lf *Lockfile) error {
	for i, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			return fmt.Errorf("go.sum:%d: bad line %q", i+1, line)
		}
		if strings.HasSuffix(f[1], "/go.mod") {
			continue
		}
		lf.add(f[0], f[1], f[2])
	}
	return nil
}

// DepChangeKind は依存の変更の種類。
type DepChangeKind string

const (
	DepAdded    DepChangeKind = "added"
	DepRemoved  DepChangeKind = "removed"
	DepUpdated  DepChangeKind = "updated"
	DepTampered DepChangeKind = "tampered" // バージョンは同じまま中身の指紋が変わった
)

// DepChange は 1 パッケージ分の変更。
type DepChange struct {
	Kind   DepChangeKind
	Name   string
	From   []string // 消えたバージョン
	To     []string // 増えたバージョン
	Direct bool
}

// DiffLock は 2 つの lock ファイルを比べ、名前順の変更一覧を返す。
func DiffLock(base, head Lockfile) []DepChange {
	names := map[string]bool{}
	for n := range base.Packages {
		names[n] = true
	}
	for n := range head.Packages {
		names[n] = true
	}
	var out []DepChange
	for _, name := range slices.Sorted(maps.Keys(names)) {
		b, h := base.Packages[name], head.Packages[name]
		direct := head.Direct[name] || base.Direct[name]
		from, to := minus(b, h), minus(h, b)
		switch {
		case len(b) == 0:
			out = append(out, DepChange{Kind: DepAdded, Name: name, To: to, Direct: direct})
		case len(h) == 0:
			out = append(out, DepChange{Kind: DepRemoved, Name: name, From: from, Direct: direct})
		case len(from) > 0 || len(to) > 0:
			out = append(out, DepChange{Kind: DepUpdated, Name: name, From: from, To: to, Direct: direct})
		}
		var tampered []string
		for v, fp := range h {
			if old, ok := b[v]; ok && old != "" && fp != "" && old != fp {
				tampered = append(tampered, v)
			}
		}
		if len(tampered) > 0 {
			slices.Sort(tampered)
			out = append(out, DepChange{Kind: DepTampered, Name: name, To: tampered, Direct: direct})
		}
	}
	return out
}

func minus(a, b map[string]string) []string {
	var out []string
	for v := range a {
		if _, ok := b[v]; !ok {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// DefaultMaxDepLines は 1 つの lock ファイルの要約に載せる変更の数の上限。
const DefaultMaxDepLines = 200

// RenderDeps は lock ファイル 1 つ分の変更一覧を書き出す。
// 中身だけ変わったもの（改ざんの疑い）を先頭に置き、件数で切っても落ちないようにする。
func RenderDeps(p string, changes []DepChange, maxLines int) string {
	count := map[DepChangeKind]int{}
	for _, c := range changes {
		count[c.Kind]++
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (依存の変更: 追加 %d・更新 %d・削除 %d", p, count[DepAdded], count[DepUpdated], count[DepRemoved])
	if n := count[DepTampered]; n > 0 {
		fmt.Fprintf(&b, "・⚠ 中身だけ変更 %d", n)
	}
	b.WriteString(") ===\n")

	written := 0
	for _, kind := range []DepChangeKind{DepTampered, DepAdded, DepUpdated, DepRemoved} {
		var lines []string
		for _, c := range changes {
			if c.Kind == kind {
				lines = append(lines, renderDep(c))
			}
		}
		if len(lines) == 0 {
			continue
		}
		b.WriteString(depHeading[kind])
		b.WriteByte('\n')
		for _, l := range lines {
			if written >= maxLines && kind != DepTampered {
				fmt.Fprintf(&b, "- ほか %d 件\n", len(changes)-written)
				b.WriteByte('\n')
				return b.String()
			}
			b.WriteString(l)
			written++
		}
	}
	b.WriteByte('\n')
	return b.String()
}

var depHeading = map[DepChangeKind]string{
	DepTampered: "⚠ バージョンは同じまま中身（integrity / ハッシュ）が変わった:",
	DepAdded:    "追加:",
	DepUpdated:  "更新:",
	DepRemoved:  "削除:",
}

func renderDep(c DepChange) string {
	var s string
	switch c.Kind {
	case DepAdded, DepTampered:
		s = fmt.Sprintf("%s %s", c.Name, strings.Join(c.To, ", "))
	case DepRemoved:
		s = fmt.Sprintf("%s %s", c.Name, strings.Join(c.From, ", "))
	case DepUpdated:
		switch {
		case len(c.From) == 0:
			s = fmt.Sprintf("%s +%s", c.Name, strings.Join(c.To, ", +"))
		case len(c.To) == 0:
			s = fmt.Sprintf("%s -%s", c.Name, strings.Join(c.From, ", -"))
		default:
			s = fmt.Sprintf("%s %s → %s", c.Name, strings.Join(c.From, ", "), strings.Join(c.To, ", "))
		}
	}
	if c.Direct {
		s += "（直接）"
	}
	return "- " + s + "\n"
}
