package plugin

import (
	"os"
	"path/filepath"
	"testing"
)

func examplesRoot() string {
	return filepath.Join("..", "examples", "plugins")
}

func TestShippedExamplesLoad(t *testing.T) {
	root := examplesRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Skipf("no examples directory: %v", err)
	}
	var seen int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		p, err := LoadDir(dir, e.Name())
		if err != nil {
			t.Errorf("example %q does not load: %v", e.Name(), err)
			continue
		}
		seen++
		if p.ID != e.Name() {
			t.Errorf("example %q declares id %q (must match the directory)", e.Name(), p.ID)
		}
		switch p.Category() {
		case CategoryProcess, CategoryTool, CategoryAppearance:
		default:
			t.Errorf("example %q has category %q", e.Name(), p.Category())
		}
	}
	if seen < 3 {
		t.Fatalf("expected at least 3 examples (one per category), found %d", seen)
	}
}

func TestExamplesCoverAllThreeCategories(t *testing.T) {
	entries, err := os.ReadDir(examplesRoot())
	if err != nil {
		t.Skipf("no examples directory: %v", err)
	}
	got := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := LoadDir(filepath.Join(examplesRoot(), e.Name()), e.Name())
		if err != nil {
			continue
		}
		if _, ok := got[p.Category()]; !ok {
			got[p.Category()] = p.ID
		}
	}
	for _, want := range []string{CategoryProcess, CategoryTool, CategoryAppearance} {
		if got[want] == "" {
			t.Errorf("no example covers the %q category", want)
		}
	}
}

func TestExampleProcessDemoIsSelfContained(t *testing.T) {
	dir := filepath.Join(examplesRoot(), "process-demo")
	p, err := LoadDir(dir, "process-demo")
	if err != nil {
		t.Skipf("no process example: %v", err)
	}
	if p.Process == nil {
		t.Fatal("the process example declares no process")
	}
	for _, a := range p.Process.Args {
		if filepath.IsAbs(a) {
			t.Errorf("argument %q is an absolute path; the example must be self-contained", a)
		}
	}
	if p.Process.HealthCheck == nil {
		t.Error("the process example should declare a health check (that is the interesting part)")
	}
	if p.Process.Expose == nil || !p.Process.Expose.Tool {
		t.Error("the process example should expose itself so the model can query it")
	}
}

func TestExampleBootAnimDeclaresEntry(t *testing.T) {
	entries, err := os.ReadDir(examplesRoot())
	if err != nil {
		t.Skipf("no examples directory: %v", err)
	}
	var seen int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := LoadDir(filepath.Join(examplesRoot(), e.Name()), e.Name())
		if err != nil || p.Boot == nil {
			continue
		}
		seen++
		entry := p.BootEntryFile()
		full, err := p.FilePath(entry)
		if err != nil {
			t.Errorf("boot entry path: %v", err)
			continue
		}
		if _, err := os.Stat(full); err != nil {
			t.Errorf("boot entry %q is missing on disk", entry)
		}
	}
	if seen == 0 {
		t.Skip("no boot-anim example shipped")
	}
}
