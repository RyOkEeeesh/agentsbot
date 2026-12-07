package prep

import (
	"fmt"
	"path"
	"strings"
)

// DefaultExclude はどのリポジトリでもレビューしないファイルの既定パターン（ロックファイル）。
// package.json や go.mod などのマニフェストは除外しないので、依存の変更はそちらで見える。
// 生成物などリポジトリごとの除外は、各リポジトリの IgnoreFile に書く。
// 書き方は .gitignore に合わせている（Match を参照）。
var DefaultExclude = []string{
	"*.lock",
	"*.lockb",
	"package-lock.json",
	"pnpm-lock.yaml",
	"go.sum",
}

// IgnoreFile はリポジトリのルートに置く除外パターンのファイル。
// 書いたパターンは既定の後ろに足される。"!" で始めると、それより前のパターンでの除外を取り消す。
const IgnoreFile = ".reviewbotignore"

// ParseIgnore は除外ファイルの中身をパターンの一覧にする。空行と "#" で始まる行は無視する。
func ParseIgnore(data []byte) []string {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

const (
	DefaultMaxBytes = 200 * 1024
	DefaultMaxFiles = 100
)

// Options は前処理の設定。0 や nil の項目は既定値を使う。
type Options struct {
	Exclude  []string // nil なら DefaultExclude。空のスライスなら何も除外しない。後ろのパターンほど優先
	MaxBytes int      // エージェントに渡す diff 本文（Render の結果）の上限
	MaxFiles int      // 本文に載せるファイル数の上限
}

func (o Options) withDefaults() Options {
	if o.Exclude == nil {
		o.Exclude = DefaultExclude
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.MaxFiles <= 0 {
		o.MaxFiles = DefaultMaxFiles
	}
	return o
}

// SkipReason は本文に載せなかった理由。
type SkipReason string

const (
	SkipExcluded SkipReason = "excluded" // 除外パターンに一致
	SkipBinary   SkipReason = "binary"
	SkipLimit    SkipReason = "limit" // サイズかファイル数の上限を超えた
)

// Skipped は本文に載せなかったファイル。
type Skipped struct {
	Path    string
	Reason  SkipReason
	Pattern string // SkipExcluded のときに一致したパターン
}

// Prepared はエージェントに渡す形に整えた diff。
type Prepared struct {
	Files   []File    // 本文に載せたファイル
	Skipped []Skipped // 載せなかったファイル（diff での順）
	Text    string    // 行番号付きの本文
	Deps    string    // lock ファイルの依存の変更一覧（pipeline が AddDeps で足す）
}

// Prepare は除外パターンとサイズ上限を当て、本文を組み立てる。
//
// 上限は diff の順に詰めていき、入らないファイルは飛ばして次を試す（後ろの小さいファイルは載る）。
// 飛ばしたファイルもエージェントは checkout から読めるので、Skipped として一覧を渡す。
func Prepare(files []File, opt Options) Prepared {
	opt = opt.withDefaults()
	var out Prepared
	var b strings.Builder
	for _, f := range files {
		p := f.Path()
		if pat, ok := matchAny(opt.Exclude, f); ok {
			out.Skipped = append(out.Skipped, Skipped{Path: p, Reason: SkipExcluded, Pattern: pat})
			continue
		}
		if f.Binary {
			out.Skipped = append(out.Skipped, Skipped{Path: p, Reason: SkipBinary})
			continue
		}
		chunk := Render(f)
		if len(out.Files) >= opt.MaxFiles || b.Len()+len(chunk) > opt.MaxBytes {
			out.Skipped = append(out.Skipped, Skipped{Path: p, Reason: SkipLimit})
			continue
		}
		b.WriteString(chunk)
		out.Files = append(out.Files, f)
	}
	out.Text = b.String()
	return out
}

// Render は 1 ファイル分の diff を、新ファイル側の行番号付きで書き出す。
// 行コメントは新ファイル側の行番号で付けるので、エージェントが番号を数え間違えないようにする。
// 削除されたファイルは中身を載せず、見出しだけにする。
//
//	=== main.go (変更) ===
//	@@ -1,3 +1,5 @@
//	     1  package main
//	       -import "fmt"
//	     2 +import (
func Render(f File) string {
	var b strings.Builder
	switch {
	case f.OldPath == "":
		fmt.Fprintf(&b, "=== %s (追加) ===\n", f.NewPath)
	case f.NewPath == "":
		removed := 0
		for _, h := range f.Hunks {
			removed += len(h.Lines)
		}
		fmt.Fprintf(&b, "=== %s (削除: %d 行) ===\n\n", f.OldPath, removed)
		return b.String()
	case f.OldPath != f.NewPath:
		fmt.Fprintf(&b, "=== %s (名前変更: %s から) ===\n", f.NewPath, f.OldPath)
	default:
		fmt.Fprintf(&b, "=== %s (変更) ===\n", f.NewPath)
	}
	for _, h := range f.Hunks {
		b.WriteString(h.Header)
		b.WriteByte('\n')
		for _, l := range h.Lines {
			if l.NewLine > 0 {
				fmt.Fprintf(&b, "%6d %c%s\n", l.NewLine, l.Kind, l.Text)
			} else {
				fmt.Fprintf(&b, "%6s %c%s\n", "", l.Kind, l.Text)
			}
		}
	}
	b.WriteByte('\n')
	return b.String()
}

// matchAny は旧パス・新パスのどちらかが除外されるかと、決め手になったパターンを返す。
func matchAny(patterns []string, f File) (string, bool) {
	for _, p := range []string{f.NewPath, f.OldPath} {
		if p == "" {
			continue
		}
		if pat, ok := Excluded(patterns, p); ok {
			return pat, true
		}
	}
	return "", false
}

// Excluded は .gitignore と同じく、一致した最後のパターンで除外するかを決める。
// "!" で始まるパターンが最後に一致すれば除外しない。
func Excluded(patterns []string, p string) (pattern string, excluded bool) {
	for _, pat := range patterns {
		neg := strings.HasPrefix(pat, "!")
		if !Match(strings.TrimPrefix(pat, "!"), p) {
			continue
		}
		if neg {
			pattern, excluded = "", false
		} else {
			pattern, excluded = pat, true
		}
	}
	return pattern, excluded
}

// Match は .gitignore と同じ要領で 1 つのパターンを当てる（"**" は扱わない。否定 "!" は Excluded で扱う）。
//
//   - 末尾が "/" ならディレクトリにだけ一致し、その下のファイルすべてが対象になる
//   - 途中に "/" を含むならリポジトリのルートから当てる。含まなければどの階層の名前にも当てる
//   - "*" "?" "[...]" は path.Match と同じ（"/" はまたがない）
func Match(pattern, p string) bool {
	dirOnly := strings.HasSuffix(pattern, "/")
	pattern = strings.TrimSuffix(pattern, "/")
	anchored := strings.Contains(pattern, "/")
	pattern = strings.TrimPrefix(pattern, "/")
	if pattern == "" {
		return false
	}

	segs := strings.Split(p, "/")
	n := len(segs)
	if dirOnly {
		n-- // 最後の要素はファイル名なので、ディレクトリとしては見ない
	}
	for i := 1; i <= n; i++ {
		target := segs[i-1]
		if anchored {
			target = strings.Join(segs[:i], "/")
		}
		if ok, _ := path.Match(pattern, target); ok {
			return true
		}
	}
	return false
}
