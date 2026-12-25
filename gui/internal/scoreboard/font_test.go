package scoreboard

import (
	"sync"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/gui/internal/plex"
)

// fonts are the fonts of the program without the ones of the computer, so that every
// computer measures the same sizes.
var fonts = sync.OnceValues(func() (sans, code *ggui.Font) { return plex.Fonts(plex.Read) })
