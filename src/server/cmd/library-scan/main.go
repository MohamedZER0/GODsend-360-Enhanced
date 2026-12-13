// Command library-scan writes a private local inventory to stdout.
package main

import (
	"encoding/json"
	"fmt"
	"godsend/services/library"
	"os"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: library-scan ROOT")
		os.Exit(2)
	}
	items, err := library.Scan(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "scan failed:", err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(items); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
