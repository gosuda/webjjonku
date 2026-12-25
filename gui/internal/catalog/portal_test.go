package catalog

import (
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/settings"
)

// Portal is a program of another project, so a person must know before the download.
func TestTheTextsSayThatPortalIsDownloaded(t *testing.T) {
	button, _ := ByID(DoPortal)
	_, question := Risk(settings.RiskPortal)
	for name, text := range map[string]string{"button": button.Help, "question": question} {
		if !strings.Contains(text, "downloads the official Portal program") || !strings.Contains(text, "GitHub") {
			t.Errorf("%s: %q", name, text)
		}
	}
}
