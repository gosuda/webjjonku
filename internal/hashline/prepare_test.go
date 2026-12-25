package hashline

import (
	"os"
	"slices"
	"testing"
)

// recordingFileIO notes which files an edit writes.
type recordingFileIO struct {
	*memFileIO
	written []string
}

func (r *recordingFileIO) WriteFileAtomic(canonical string, data []byte, perm *os.FileMode) (os.FileMode, error) {
	r.written = append(r.written, canonical)
	return r.memFileIO.WriteFileAtomic(canonical, data, perm)
}

// The preparation takes long, and an editor of the person can save a file during it. The tag
// ignores spaces at the end of a line, so a section can change a file that already was right.
func TestAnEditWritesNoFileWithoutItsPreparation(t *testing.T) {
	const a, b = "one\n", "same\n"
	fs := &recordingFileIO{memFileIO: newMemFileIO(map[string]string{"a.txt": a, "b.txt": b})}
	canonical := func(name string) string {
		path, err := fs.ResolveCanonical(name)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	store := NewEditStore()
	store.RecordSnapshot(canonical("a.txt"), a, nil)
	store.RecordSnapshot(canonical("b.txt"), b, nil)
	var prepared []string
	res, err := store.ApplyWithOptions(t.Context(), "[a.txt#"+FileHash(a)+"]\nPUT 1:\n+two\n[b.txt#"+FileHash(b)+"]\nPUT 1:\n+same\n", fs, ApplyOptions{
		Prepare: func(paths []string) error {
			prepared = append(prepared, paths...)
			_, err := fs.memFileIO.WriteFileAtomic(canonical("b.txt"), []byte("same  \n"), nil)
			return err
		},
	})
	if err != nil || len(res.Modified) != 2 {
		t.Fatalf("result %+v, error %v", res, err)
	}
	for _, path := range fs.written {
		if !slices.Contains(prepared, path) {
			t.Errorf("it writes %s and prepared only %v", path, prepared)
		}
	}
}
