package bazon

import "strings"

// PhotoRequest modes for the parts flow. The words that select a mode are
// configured in the bridge (configurable deterministic word lists); the
// connector only needs the resulting mode. Empty/None is treated as a preview
// when an options listing shows photos, preserving the default flow.
const (
	PhotoRequestNone    = ""
	PhotoRequestPreview = "preview"
	PhotoRequestAll     = "all"
	PhotoRequestMore    = "more"
)

func normalizePhotoRequest(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case PhotoRequestAll:
		return PhotoRequestAll
	case PhotoRequestMore:
		return PhotoRequestMore
	case PhotoRequestPreview:
		return PhotoRequestPreview
	default:
		return PhotoRequestNone
	}
}
