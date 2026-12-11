package workload

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadThinkFileFlatList(t *testing.T) {
	p := filepath.Join(t.TempDir(), "flat.json")
	os.WriteFile(p, []byte("[100, 250, 500]"), 0o644)
	ds, err := LoadThinkFile(p)
	if err != nil || len(ds) != 3 {
		t.Fatalf("got %v %v", ds, err)
	}
	if ds[1] != 250*time.Millisecond {
		t.Errorf("ds[1] = %v, want 250ms", ds[1])
	}
}

func TestLoadThinkFileWrappedObject(t *testing.T) {
	p := filepath.Join(t.TempDir(), "wrapped.json")
	os.WriteFile(p, []byte(`{"thinkMs":[10, 20, 30]}`), 0o644)
	ds, err := LoadThinkFile(p)
	if err != nil || len(ds) != 3 {
		t.Fatalf("got %v %v", ds, err)
	}
}

func TestLoadThinkFileRejectsGarbage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(p, []byte(`{"bogus":"value"}`), 0o644)
	if _, err := LoadThinkFile(p); err == nil {
		t.Fatal("want error on malformed file, got nil")
	}
}

// Same samples + same seed → same per-agent sequence. Acceptance criterion #5.
func TestSampledThinkDeterministic(t *testing.T) {
	samples := []time.Duration{10, 100, 500, 1000}
	s1 := NewSampledThink(samples, 7)
	s2 := NewSampledThink(samples, 7)
	for i := 0; i < 32; i++ {
		if a, b := s1.Next(), s2.Next(); a != b {
			t.Fatalf("sample %d: %v vs %v", i, a, b)
		}
	}
}
