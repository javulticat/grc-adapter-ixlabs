package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
	"github.com/javulticat/grc-adapter-ixlabs/internal/ixlabs"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "check" {
		if _, err := ixlabs.New(os.Getenv, 50*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "invalid adapter environment")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, "adapter environment is valid")
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: grc-adapter-ixlabs [check]")
		os.Exit(2)
	}
	if err := provider.Serve(context.Background(), os.Stdin, os.Stdout, func() (provider.Provider, error) { return ixlabs.New(os.Getenv, 50*time.Second) }); err != nil {
		fmt.Fprintln(os.Stderr, "invalid adapter protocol request")
		os.Exit(1)
	}
}
