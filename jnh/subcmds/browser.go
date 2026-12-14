package subcmds

import (
	"os/exec"
	"runtime"
)

// openBrowser tries to open url in the user's default browser. It returns an
// error (e.g. on a headless host) so callers can fall back to the device-code
// flow. It does not wait for the browser to exit.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default: // linux, *bsd
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
