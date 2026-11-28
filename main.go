package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/oshinko/utakata-proto/internal"
)

var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("Utakata %s\n", version)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "hash-password" {
		if err := internal.GenerateUploadPassword(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := internal.Run(); err != nil {
		slog.Error("service failed", "error", err)
		os.Exit(1)
	}
}
