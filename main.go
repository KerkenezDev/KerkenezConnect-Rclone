// KerkenezConnect-Rclone: slim-importer, security-hardened rclone engine
// for Kerkenez Connect LAN Share.
//
// Only the local and sftp backends and minimal RC + serve commands are
// compiled in. All other cloud backends, dynamic plugins, mount drivers,
// and dangerous CLI commands are excluded at compile time.
package main

import (
	"fmt"
	"os"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/sftp"
	"github.com/rclone/rclone/cmd"
	_ "github.com/rclone/rclone/cmd/rcd"
	_ "github.com/rclone/rclone/cmd/serve"
	_ "github.com/rclone/rclone/cmd/serve/http"
	_ "github.com/rclone/rclone/cmd/serve/sftp"
	_ "github.com/rclone/rclone/cmd/version"
)

// kcVersion is overridden at release build time via -ldflags "-X main.kcVersion=<tag>".
var kcVersion = "dev"

func main() {
	applyHardening()
	if err := validateCLIArgs(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(2)
	}
	cmd.Main()
}
