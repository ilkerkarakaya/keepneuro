package main

import (
	"context"
	"fmt"
	"io"

	"github.com/ilkerkarakaya/keepneuro/internal/projectmap"
)

const mapUsage = `usage: kn map explain NAME [--limit N]       what refers to a document, note, part name, code file or code name
       kn map path FROM TO [--names]         how two of them are connected`

func runMap(ctx context.Context, rest []string, stdout, stderr io.Writer) int {
	const sub = "map"
	fs := newFS(sub, stderr)
	root := fs.String("root", ".", "project root directory")
	limit := fs.Int("limit", 8, "most entries per section")
	names := fs.Bool("names", false, "also connect texts that only mention the same name")
	if !parseArgs(fs, rest, "names") {
		return 2
	}
	args := fs.Args()
	if !(len(args) == 2 && args[0] == "explain" || len(args) == 3 && args[0] == "path") || *limit < 1 {
		fmt.Fprintln(stderr, mapUsage)
		return 2
	}
	store, _, err := openRO(*root)
	if err != nil {
		return fail(stderr, sub, err)
	}
	defer store.Close()
	g, err := projectmap.Build(ctx, store)
	if err != nil {
		return fail(stderr, sub, err)
	}
	if args[0] == "explain" {
		text, ok := g.Explain(args[1], *limit)
		if !ok {
			fmt.Fprintf(stderr, "map: nothing in this project is called %q. Try kn recall.\n", args[1])
			return 1
		}
		fmt.Fprint(stdout, text)
		printLimits(stdout, g)
		return 0
	}
	ends := make([]string, 2)
	for i, q := range args[1:] {
		found := g.Find(q)
		if len(found) == 0 {
			fmt.Fprintf(stderr, "map: nothing in this project is called %q.\n", q)
			return 1
		}
		if len(found) > 1 {
			text, _ := g.Explain(q, *limit)
			fmt.Fprint(stderr, text)
			return 1
		}
		ends[i] = found[0]
	}
	path := g.Path(ends[0], ends[1], *names)
	if path == nil {
		if !*names && ends[0] != ends[1] && g.Path(ends[0], ends[1], true) != nil {
			fmt.Fprintln(stdout, "No connection that the files state themselves. They share names in their text, which can be a coincidence. --names shows that path.")
		} else {
			fmt.Fprintln(stdout, "No connection found.")
		}
		return 0
	}
	if *names {
		fmt.Fprintln(stdout, "Steps with \"mentions\" only mean that a name occurs in the text.")
	}
	fmt.Fprint(stdout, g.DescribePath(ends[0], path))
	printLimits(stdout, g)
	return 0
}

func printLimits(w io.Writer, g *projectmap.Graph) {
	for _, l := range g.Limits {
		fmt.Fprintln(w, "Note:", l)
	}
}
