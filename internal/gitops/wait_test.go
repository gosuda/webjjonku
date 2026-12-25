package gitops

import (
	"path/filepath"
	"testing"
	"time"
)

// Git can leave a program behind that holds its output open, such as a helper of a filter
// or the shared connection of ssh. Git itself is done then.
func TestGitIsDoneWhenItsOwnProcessEnds(t *testing.T) {
	repo := initTestRepo(t)
	runRawGit(t, repo, "config", "filter.slow.clean", "sleep 20 >/dev/null & cat")
	writeFile(t, filepath.Join(repo, ".gitattributes"), "*.slow filter=slow\n")
	writeFile(t, filepath.Join(repo, "note.slow"), "text\n")

	begin := time.Now()
	if _, err := Commit(t.Context(), repo, CommitRequest{Message: "Add a note", StageAll: true}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 12*time.Second {
		t.Fatalf("the commit needed %s", took.Round(time.Second))
	}
	if got := runRawGit(t, repo, "status", "--porcelain"); got != "" {
		t.Fatalf("not in the commit: %s", got)
	}
}
