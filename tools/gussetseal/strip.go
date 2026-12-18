package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

// stripLTOMain runs `gussetseal -strip-lto`: either -o OUT.a IN.a, or -tree DIR.
// It returns the process exit code.
func stripLTOMain(out, tree string, args []string) int {
	return stripLTOMainWith(out, tree, args, os.Stdout, os.Stderr, func() { flag.Usage() })
}

func stripLTOMainWith(out, tree string, args []string, stdout, stderr io.Writer, usage func()) int {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	switch {
	case tree != "" && out == "" && len(args) == 0:
		n, err := ltostrip.StripTree(ctx, tree)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return exitFailed
		}
		fmt.Fprintf(stdout, "gussetseal: stripped LTO sections from %d archive(s) under %s\n", n, tree)
		return exitClean
	case tree == "" && out != "" && len(args) == 1:
		res, err := ltostrip.Strip(ctx, args[0], out)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return exitFailed
		}
		fmt.Fprintf(stdout, "gussetseal: wrote %s: removed %v from %d of %d members\n", out, res.Removed, res.Stripped, res.Members)
		return exitClean
	}
	usage()
	return exitUsage
}
