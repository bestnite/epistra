// Command openapi prints the Mail API OpenAPI document without opening a
// database, starting a server or importing the embedded web assets.
package main

import (
	"fmt"
	"os"

	"mail/internal/api"
)

const version = "1.0.0"

func main() {
	spec, err := api.OpenAPISpec(version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "openapi: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.Stdout.Write(append(spec, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "openapi: write: %v\n", err)
		os.Exit(1)
	}
}
