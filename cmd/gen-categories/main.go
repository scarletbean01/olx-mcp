// Command gen-categories regenerates internal/olx/categories.json, the built-in
// category snapshot, from a saved copy of the olx.ua home page:
//
//	gen-categories home.html > internal/olx/categories.json
//
// It only reads the file it is given and writes to stdout: no network, no
// implicit file writes. (This used to be a test that wrote files, which made
// "go test" capable of modifying the tree.)
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"olx-mcp/internal/olx"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gen-categories <saved olx.ua home page.html> > internal/olx/categories.json")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	cats, err := olx.ParseCategories(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	if err := enc.Encode(cats); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
