package prep

import "testing"

const sample = `diff --git a/main.go b/main.go
index 111..222 100644
--- a/main.go
+++ b/main.go
@@ -1,3 +1,5 @@
 package main
-import "fmt"
+import (
+	"fmt"
+)

@@ -10,2 +11,3 @@ func main() {
 	fmt.Println("a")
++++ looks like a header but is an added line
 }
diff --git a/old.txt b/old.txt
deleted file mode 100644
index 333..000
--- a/old.txt
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/new.txt b/new.txt
new file mode 100644
index 000..444
--- /dev/null
+++ b/new.txt
@@ -0,0 +1,2 @@
+hello
+world
\ No newline at end of file
diff --git a/img.png b/img.png
index 555..666 100644
Binary files a/img.png and b/img.png differ
`

func TestParse(t *testing.T) {
	files, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("len(files) = %d", len(files))
	}

	m := files[0]
	if m.OldPath != "main.go" || m.NewPath != "main.go" || len(m.Hunks) != 2 {
		t.Fatalf("main.go: %+v", m)
	}
	h2 := m.Hunks[1].Lines
	if len(h2) != 3 || h2[1].Kind != Added || h2[1].NewLine != 12 || h2[1].Text != "+++ looks like a header but is an added line" {
		t.Errorf("hunk 2 = %+v", h2)
	}

	if files[1].NewPath != "" || files[1].OldPath != "old.txt" || files[1].Path() != "old.txt" {
		t.Errorf("deleted: %+v", files[1])
	}
	if files[2].OldPath != "" || files[2].NewPath != "new.txt" || len(files[2].Hunks[0].Lines) != 2 {
		t.Errorf("new: %+v", files[2])
	}
	if !files[3].Binary {
		t.Errorf("binary: %+v", files[3])
	}
}

func TestValidLinesAndFirstAdded(t *testing.T) {
	files, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	v := ValidLines(files)
	for _, line := range []int{1, 2, 3, 4, 5, 11, 12, 13} {
		if !v["main.go"][line] {
			t.Errorf("main.go:%d should be valid", line)
		}
	}
	for _, line := range []int{6, 10, 14} {
		if v["main.go"][line] {
			t.Errorf("main.go:%d should not be valid", line)
		}
	}
	if _, ok := v["old.txt"]; ok {
		t.Error("deleted file should have no valid lines")
	}
	if !v["new.txt"][2] {
		t.Error("new.txt:2 should be valid")
	}

	path, line, ok := FirstAddedLine(files)
	if !ok || path != "main.go" || line != 2 {
		t.Errorf("FirstAddedLine = %s:%d %v", path, line, ok)
	}
}
