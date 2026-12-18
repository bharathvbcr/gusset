package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
	"github.com/bharathvbcr/gusset/tools/internal/cliexit"
)

// stripLTOMain runs `gussetseal -strip-lto`: either -o OUT.a IN.a, or -tree DIR.
// It returns the process exit code.
func stripLTOMain(out, tree string, args []string) int {
	return stripLTOMainIO(out, tree, args, os.Stdout, os.Stderr, func(w io.Writer) {
		fmt.Fprintln(w, "usage: gussetseal -strip-lto -o OUT.a IN.a")
		fmt.Fprintln(w, "       gussetseal -strip-lto -tree DIR")
	})
}

func stripLTOMainIO(out, tree string, args []string, stdout, stderr io.Writer, usage func(io.Writer)) int {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	switch {
	case tree != "" && out == "" && len(args) == 0:
		n, err := ltostrip.StripTree(ctx, tree)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return cliexit.Failed
		}
		fmt.Fprintf(stdout, "gussetseal: stripped LTO sections from %d archive(s) under %s\n", n, tree)
		return cliexit.Clean
	case tree == "" && out != "" && len(args) == 1:
		res, err := ltostrip.Strip(ctx, args[0], out)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return cliexit.Failed
		}
		fmt.Fprintf(stdout, "gussetseal: wrote %s: removed %v from %d of %d members\n", out, res.Removed, res.Stripped, res.Members)
		return cliexit.Clean
	}
	if usage != nil {
		usage(stderr)
	}
	return cliexit.Usage
}
