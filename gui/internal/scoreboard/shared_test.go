package scoreboard

import (
	"encoding/json"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/gui/internal/catalog"
)

const (
	english = "en"
	korean  = "ko"
)

// window is a panel that several checks use one after another, because they only look.
type window struct {
	mu sync.Mutex
	x  *panel
}

func (w *window) use(t *testing.T, look func(x *panel)) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	x := *w.x
	x.t = t
	look(&x)
}

// inBoth returns one window for each language. They close after all checks of the row.
func inBoth(t *testing.T, o setup) map[string]*window {
	t.Helper()
	out := map[string]*window{}
	for _, lang := range []string{english, korean} {
		o.lang = lang
		out[lang] = &window{x: open(t, o)}
	}
	return out
}

func readFile(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

// entry is what the panel says about a setting.
func entry(t *testing.T, id string) catalog.Entry {
	t.Helper()
	e, ok := catalog.ByID(id)
	if !ok {
		t.Fatalf("the panel does not know %s", id)
	}
	return e
}

// whole reports whether a person sees a node without a scroll.
func whole(n ggui.SemNode) bool {
	return n.Full.Size.H > 0 && math.Abs(float64(n.Full.Size.H-n.Rect.Size.H)) < 0.5 && math.Abs(float64(n.Full.Size.W-n.Rect.Size.W)) < 0.5
}

// scrollTo brings a control into the window and returns it.
func (x *panel) scrollTo(role ggui.Role, name string) (ggui.SemNode, bool) {
	n, ok := x.find(role, name)
	if ok && (n.Offscreen || n.Rect != n.Full) {
		x.p.PerformAction(n.ID, ggui.SemanticsAction{Kind: ggui.ActionScrollIntoView})
		x.p.Settle(time.Second)
		n, ok = x.find(role, name)
	}
	return n, ok && n.Rect.Size.W > 0 && n.Rect.Size.H > 0
}
