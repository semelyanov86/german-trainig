package theme

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRandomTheme(t *testing.T) {
	path := filepath.Join(t.TempDir(), "themes.txt")
	if err := os.WriteFile(path, []byte("\r\n  Reisen \r\n\nKochen\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		got, err := RandomTheme(path)
		if err != nil || (got != "Reisen" && got != "Kochen") {
			t.Fatalf("%q %v", got, err)
		}
	}
	if err := os.WriteFile(path, []byte("\n \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RandomTheme(path); err == nil {
		t.Fatal("empty themes file accepted")
	}
	if _, err := RandomTheme(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing themes file accepted")
	}
}
