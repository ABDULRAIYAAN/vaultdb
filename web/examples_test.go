package webui

import (
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/ABDULRAIYAAN/vaultdb/internal/engine"
	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

// example is one button in the playground's terminal (web/src/examples.json).
type example struct {
	Title string   `json:"title"`
	Hint  string   `json:"hint"`
	Cmds  []string `json:"cmds"`
}

func loadExamples(t *testing.T) []example {
	t.Helper()
	data, err := os.ReadFile("src/examples.json")
	if err != nil {
		t.Fatal(err)
	}
	var exs []example
	if err := json.Unmarshal(data, &exs); err != nil {
		t.Fatalf("examples.json: %v", err)
	}
	if len(exs) == 0 {
		t.Fatal("examples.json has no examples")
	}
	return exs
}

// runExample runs one example's commands the way the page does: one line at a
// time, in the same kind of session the WebAssembly build uses.
func runExample(t *testing.T, s *engine.Session, ex example) {
	t.Helper()
	for _, cmd := range ex.Cmds {
		reply := s.ExecuteLine(cmd)
		// Contains, not HasPrefix, so an error inside an EXEC reply counts too.
		if strings.Contains(reply, "(error)") {
			t.Errorf("%q: %s\n got: %s", ex.Title, cmd, reply)
		}
	}
	if s.InTransaction() {
		t.Errorf("%q leaves the session inside MULTI, so the next command would only be queued", ex.Title)
	}
}

func TestExamplesRunWithoutErrors(t *testing.T) {
	seen := map[string]bool{}
	for _, ex := range loadExamples(t) {
		if ex.Title == "" || ex.Hint == "" || len(ex.Cmds) == 0 {
			t.Errorf("example %+v needs a title, a hint and at least one command", ex)
		}
		if seen[ex.Title] {
			t.Errorf("two examples are called %q", ex.Title)
		}
		seen[ex.Title] = true
		t.Run(ex.Title, func(t *testing.T) {
			runExample(t, engine.New(store.New()).NewSession(), ex)
		})
	}
}

// A visitor can click every example, one after another, in the same database.
// They must not trip over each other's tables and keys.
func TestExamplesRunTogether(t *testing.T) {
	s := engine.New(store.New()).NewSession()
	for _, ex := range loadExamples(t) {
		runExample(t, s, ex)
	}
}

// The site is served from the committed web/dist, so an example added to
// examples.json without running `npm run build` would never reach the page.
func TestBuiltSiteHasEveryExample(t *testing.T) {
	var bundle []byte
	err := fs.WalkDir(Files(), "assets", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), "app-") && strings.HasSuffix(d.Name(), ".js") {
			bundle, err = fs.ReadFile(Files(), path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if bundle == nil {
		t.Fatal("no app-*.js in web/dist/assets")
	}
	for _, ex := range loadExamples(t) {
		for _, s := range append([]string{ex.Title}, ex.Cmds...) {
			// esbuild picks the quote that needs no escapes, so a string is
			// either there as it is or with its " and \ escaped.
			escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
			if !strings.Contains(string(bundle), s) && !strings.Contains(string(bundle), escaped) {
				t.Errorf("web/dist is out of date: it doesn't have %q from example %q; run npm run build in web/", s, ex.Title)
				break
			}
		}
	}
}
