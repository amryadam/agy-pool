package agypool_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	maxDiagramContentColumns = 68
	standardsTestFileName    = "comment_standards_test.go"
)

var (
	specTaskLocatorPattern = regexp.MustCompile(`(?i)\b(?:Task\s+\d+|Review\s+Focus\s+#\d+|spec\s+§\d+)\b`)
	bannedCapsWordPattern  = regexp.MustCompile(`\b(?:BEFORE|ONLY|WOULD|INSIDE|NOT|MORE|TWO|DIFFERENT|FIRST|RAW|WHICH)\b`)
	debuggingDiaryPattern  = regexp.MustCompile(`(?i)\b(?:Measured,\s*not\s+reasoned|Measured\s+instead\s+of\s+argued)\b`)
	homePathLiteral        = string([]byte{'/', 'U', 's', 'e', 'r', 's', '/'})
)

func TestCommentStandardsAndHygiene(t *testing.T) {
	fset := token.NewFileSet()

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".superpowers" || name == ".worktrees" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}

		src, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read %s: %v", path, err)
			return nil
		}

		isSelf := filepath.Clean(path) == standardsTestFileName

		// Check public-repo hygiene across all Go source and test files.
		for idx, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, homePathLiteral) {
				t.Errorf("%s:%d: contains hardcoded %q home path literal", path, idx+1, homePathLiteral)
			}
		}

		file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}

		if isSelf {
			return nil
		}

		for _, group := range file.Comments {
			for _, c := range group.List {
				pos := fset.Position(c.Pos())
				lines := strings.Split(c.Text, "\n")
				for i, rawLine := range lines {
					lineNum := pos.Line + i
					checkCommentLine(t, path, lineNum, rawLine)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

func checkCommentLine(t *testing.T, path string, lineNum int, rawLine string) {
	t.Helper()

	if m := specTaskLocatorPattern.FindString(rawLine); m != "" {
		t.Errorf("%s:%d: comment contains spec/task locator %q (state the rule itself)", path, lineNum, m)
	}
	if m := bannedCapsWordPattern.FindString(rawLine); m != "" {
		t.Errorf("%s:%d: comment uses banned ALL-CAPS emphasis word %q", path, lineNum, m)
	}
	if m := debuggingDiaryPattern.FindString(rawLine); m != "" {
		t.Errorf("%s:%d: comment contains debugging-diary cliche %q", path, lineNum, m)
	}

	// Enforce 68 content-column limit on indented godoc preformatted diagram lines.
	if strings.HasPrefix(rawLine, "//    ") {
		content := strings.TrimPrefix(rawLine, "//")
		content = strings.TrimPrefix(content, " ")
		cols := utf8.RuneCountInString(content)
		if cols > maxDiagramContentColumns {
			t.Errorf("%s:%d: indented godoc diagram line is %d content columns (max %d): %q",
				path, lineNum, cols, maxDiagramContentColumns, content)
		}
	}
}
