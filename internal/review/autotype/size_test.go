package autotype

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCountChangedLines(t *testing.T) {
	cases := []struct {
		name string
		diff string
		want int
	}{
		{"empty", "", 0},
		{"no changed lines", "--- a/f\n+++ b/f\n@@ -0,0 +0,0 @@\n", 0},
		{"one add", "@@ -0,0 +1 @@\n+foo\n", 1},
		{"one delete", "@@ -1 +0,0 @@\n-foo\n", 1},
		{"file markers ignored", "--- a/old\n+++ b/new\n@@ -1 +1 @@\n---worker-pool=group\n+++counter\n", 2},
		{"comment in diff", "@@ -1,2 +1,2 @@\n-old\n+new\n context\n", 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, CountChangedLines(c.diff))
		})
	}
}

func TestCountChangedLinesAcrossFiles(t *testing.T) {
	diff := `diff --git a/x.sql b/x.sql
index 1111111..2222222 100644
--- a/x.sql
+++ b/x.sql
@@ -1,3 +1,3 @@
 select 1;
--- old comment
+-- new comment
+select 2;
diff --git a/y.go b/y.go
new file mode 100644
--- /dev/null
+++ b/y.go
@@ -0,0 +1 @@
+package y
`
	assert.Equal(t, 4, CountChangedLines(diff))
}

func TestCountChangedLinesAcrossCombinedFiles(t *testing.T) {
	diff := `diff --cc x
--- a/x
+++ b/x
@@@ -1,1 -1,1 +1,1 @@@
--old
++new
diff --cc y
--- a/y
+++ b/y
@@@ -1,1 -1,1 +1,1 @@@
--before
++after
`
	assert.Equal(t, 4, CountChangedLines(diff))
}
