// Command oops is undo for the files AI agents change.
// The code is in internal/oops.
package main

import (
	"os"

	"oops/internal/oops"
)

func main() { os.Exit(oops.Main()) }
