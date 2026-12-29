package tgbot

// helpers.go holds the small shared primitives the screen layer needs, so the
// router never grows a second copy of them.
import "github.com/mhsanaei/3x-ui/v3/internal/config"

// panelVersion is the version string the menu shows.
func panelVersion() string { return config.GetPanelVersion() }
