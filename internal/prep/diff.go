// Package prep はエージェントに渡す前の diff を整える（解析・除外・行番号付与・サイズ上限）。
package prep

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"
)

// File は diff の 1 ファイル分。
type File struct {
	OldPath string // 新規ファイルなら ""
	NewPath string // 削除されたファイルなら ""
	Binary  bool
	Hunks   []Hunk
}

// Path は表示・コメントに使うパス（削除されたファイルは旧パス）。
func (f File) Path() string {
	if f.NewPath != "" {
		return f.NewPath
	}
	return f.OldPath
}

// Hunk は @@ で始まる 1 ブロック。
type Hunk struct {
	Header string // "@@ -1,3 +1,4 @@ func foo" の行そのもの
	Lines  []Line
}

type LineKind byte

const (
	Context LineKind = ' '
	Added   LineKind = '+'
	Removed LineKind = '-'
)

// Line は hunk 内の 1 行。NewLine は新ファイル側の行番号（Removed なら 0）。
type Line struct {
	Kind    LineKind
	OldLine int
	NewLine int
	Text    string
}

// Parse は git 形式の unified diff を解析する。
// hunk の行数を数えて読むので、"+++" や "---" で始まる追加・削除行も取り違えない。
func Parse(diff string) ([]File, error) {
	var files []File
	var cur *File
	sc := bufio.NewScanner(strings.NewReader(diff))
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)

	var oldLeft, newLeft, oldNo, newNo int
	var hunk *Hunk

	for sc.Scan() {
		line := sc.Text()

		if hunk != nil && (oldLeft > 0 || newLeft > 0) {
			if line == "" { // 末尾の空白が削られた空の文脈行
				line = " "
			}
			switch line[0] {
			case ' ':
				oldNo++
				newNo++
				oldLeft--
				newLeft--
				hunk.Lines = append(hunk.Lines, Line{Kind: Context, OldLine: oldNo, NewLine: newNo, Text: line[1:]})
				continue
			case '+':
				newNo++
				newLeft--
				hunk.Lines = append(hunk.Lines, Line{Kind: Added, NewLine: newNo, Text: line[1:]})
				continue
			case '-':
				oldNo++
				oldLeft--
				hunk.Lines = append(hunk.Lines, Line{Kind: Removed, OldLine: oldNo, Text: line[1:]})
				continue
			case '\\': // "\ No newline at end of file"
				continue
			default:
				return nil, fmt.Errorf("unexpected line in hunk: %q", line)
			}
		}
		if hunk != nil && strings.HasPrefix(line, `\`) {
			continue
		}
		hunk = nil

		switch {
		case strings.HasPrefix(line, "diff --git "):
			files = append(files, File{})
			cur = &files[len(files)-1]
			if a, b, ok := splitGitHeader(strings.TrimPrefix(line, "diff --git ")); ok {
				cur.OldPath, cur.NewPath = a, b
			}
		case cur == nil:
			// diff より前の行（ヘッダなど）は無視する
		case strings.HasPrefix(line, "new file mode"):
			cur.OldPath = ""
		case strings.HasPrefix(line, "deleted file mode"):
			cur.NewPath = ""
		case strings.HasPrefix(line, "rename from "):
			cur.OldPath = unquote(strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			cur.NewPath = unquote(strings.TrimPrefix(line, "rename to "))
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			cur.Binary = true
		case strings.HasPrefix(line, "--- "):
			cur.OldPath = stripPrefix(strings.TrimPrefix(line, "--- "), "a/")
		case strings.HasPrefix(line, "+++ "):
			cur.NewPath = stripPrefix(strings.TrimPrefix(line, "+++ "), "b/")
		case strings.HasPrefix(line, "@@ "):
			o, oc, n, nc, err := parseHunkHeader(line)
			if err != nil {
				return nil, err
			}
			cur.Hunks = append(cur.Hunks, Hunk{Header: line})
			hunk = &cur.Hunks[len(cur.Hunks)-1]
			oldNo, newNo = o-1, n-1
			oldLeft, newLeft = oc, nc
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return files, nil
}

// ValidLines は行コメントを付けられる (path, 新ファイル側の行番号) の集合を返す。
// diff に現れる追加行と文脈行だけが対象。
func ValidLines(files []File) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	for _, f := range files {
		if f.NewPath == "" {
			continue
		}
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				if l.NewLine == 0 {
					continue
				}
				if out[f.NewPath] == nil {
					out[f.NewPath] = map[int]bool{}
				}
				out[f.NewPath][l.NewLine] = true
			}
		}
	}
	return out
}

// FirstAddedLine は最初の追加行の位置を返す（行コメントの位置確認用）。
func FirstAddedLine(files []File) (path string, line int, ok bool) {
	for _, f := range files {
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				if l.Kind == Added {
					return f.NewPath, l.NewLine, true
				}
			}
		}
	}
	return "", 0, false
}

func parseHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, err error) {
	// "@@ -l[,s] +l[,s] @@ ..."
	rest := strings.TrimPrefix(line, "@@ ")
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, 0, 0, fmt.Errorf("bad hunk header: %q", line)
	}
	parts := strings.Fields(rest[:end])
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "-") || !strings.HasPrefix(parts[1], "+") {
		return 0, 0, 0, 0, fmt.Errorf("bad hunk header: %q", line)
	}
	if oldStart, oldCount, err = parseRange(parts[0][1:]); err != nil {
		return
	}
	newStart, newCount, err = parseRange(parts[1][1:])
	return
}

func parseRange(s string) (start, count int, err error) {
	count = 1
	if i := strings.IndexByte(s, ','); i >= 0 {
		if count, err = strconv.Atoi(s[i+1:]); err != nil {
			return
		}
		s = s[:i]
	}
	start, err = strconv.Atoi(s)
	return
}

// splitGitHeader は "a/x b/y" を分ける。パスに空白がある場合は --- / +++ 行で上書きされる。
func splitGitHeader(s string) (string, string, bool) {
	if strings.HasPrefix(s, `"`) {
		return "", "", false
	}
	i := strings.Index(s, " b/")
	if i < 0 || !strings.HasPrefix(s, "a/") {
		return "", "", false
	}
	return s[2:i], s[i+3:], true
}

func stripPrefix(p, prefix string) string {
	p = unquote(strings.TrimRight(p, "\t"))
	if p == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(p, prefix)
}

func unquote(p string) string {
	if strings.HasPrefix(p, `"`) {
		if u, err := strconv.Unquote(p); err == nil {
			return u
		}
	}
	return p
}
