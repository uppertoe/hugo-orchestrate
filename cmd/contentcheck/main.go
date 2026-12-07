// Command contentcheck runs the orchestrator's pre-publish content check on
// a built site, so that an author or CI can see what the orchestrator would
// refuse:
//
//	contentcheck public/ [https://site.example.org]
//
// The optional origins are the addresses the site is served at, as in the
// site's base_url, so that a theme's absolute links to its own scripts pass.
package main

import (
	"fmt"
	"os"

	"github.com/uppertoe/hugo-orchestrate/internal/contentcheck"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: contentcheck BUILD_DIR [ORIGIN...]")
		os.Exit(2)
	}
	findings, err := contentcheck.CheckOrigins(os.Args[1], os.Args[2:]...)
	for _, f := range findings {
		fmt.Println(f)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if len(findings) > 0 {
		fmt.Fprintf(os.Stderr, "%d finding(s); the orchestrator would not publish this build.\n", len(findings))
		os.Exit(1)
	}
	fmt.Println("No findings; the orchestrator would publish this build.")
}
