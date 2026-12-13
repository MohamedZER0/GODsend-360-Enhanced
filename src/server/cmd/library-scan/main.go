// Command library-scan writes a private local inventory or an index report.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"godsend/services/library"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "scan failed:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, log io.Writer) error {
	flags := flag.NewFlagSet("library-scan", flag.ContinueOnError)
	flags.SetOutput(log)
	data := flags.String("data", "", "persistent application data directory (enables indexing)")
	var opts library.Options
	flags.BoolVar(&opts.Full, "full", false, "reread all headers")
	flags.BoolVar(&opts.AllowEmpty, "allow-empty", false, "confirm empty library")
	flags.BoolVar(&opts.AcceptMount, "accept-mount", false, "confirm replacement mount at the same location")
	progress := flags.Bool("progress", false, "report indexed scan progress on stderr")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: library-scan [options] ROOT")
	}
	root := flags.Arg(0)
	enc := json.NewEncoder(out)
	if *data == "" {
		if opts.Full || opts.AllowEmpty || opts.AcceptMount || *progress {
			return errors.New("index options require -data")
		}
		items, err := library.Scan(root)
		if err != nil {
			return err
		}
		return enc.Encode(items)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	idx, err := library.Open(*data, root)
	if err != nil {
		return err
	}
	defer idx.Close()
	if *progress {
		opts.Progress = func(r library.Report) {
			if r.Seen == 1 || r.Seen%100 == 0 {
				fmt.Fprintf(log, "seen=%d reused=%d elapsed=%s\n", r.Seen, r.Reused, r.Duration)
			}
		}
	}
	report, err := idx.Scan(ctx, opts)
	if err != nil {
		return err
	}
	return enc.Encode(report)
}
