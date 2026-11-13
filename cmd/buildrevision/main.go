package main

import (
	"fmt"
	"os"

	"github.com/javulticat/grc-adapter-ixlabs/internal/buildmetadata"
)

func main() {
	revision, err := buildmetadata.Revision(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "build revision:", err)
		os.Exit(1)
	}
	fmt.Println(revision)
}
