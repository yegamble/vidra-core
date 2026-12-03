package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/imagebackfill"
	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/settingsversion"
	"github.com/vidra/vidra-core/internal/store"
)

// The `normalize-images` subcommand re-encodes images stored BEFORE imagenorm
// sat in front of every write path: oversized avatars, banners, posters, covers
// and branding images. It is the one-time companion of the upload-time seam, and
// like `verify-blobs` it ships in the api image and runs on the api service
// (it needs the database AND the whole STORAGE_* set):
//
//	docker compose run --rm api normalize-images                  # dry run: report only
//	docker compose run --rm api normalize-images --apply --limit 100
//
// Dry-run is the default; nothing is written without --apply. Exit codes:
//
//	0  the run finished (skipped images are reported, not failures)
//	1  an operational failure: bad flags/config, database or store unreachable,
//	   a write failed, or the run was interrupted
const normalizeImagesUsage = "normalize-images [--apply] [--limit N] [--class avatar,banner,logo,poster,cover] [--concurrency 1-4] [--timeout <duration>] [--ipfs-mirror-acknowledged]"

type normalizeImagesOptions struct {
	apply       bool
	limit       int
	concurrency int
	timeout     time.Duration
	classes     map[imagenorm.Class]bool
	ipfsAck     bool
}

func parseNormalizeImagesFlags(args []string, stderr io.Writer) (normalizeImagesOptions, error) {
	fs := flag.NewFlagSet("normalize-images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: api %s\n\n", normalizeImagesUsage)
		fs.PrintDefaults()
	}
	var (
		apply       = fs.Bool("apply", false, "write the changes (the default is a dry run that changes nothing)")
		dryRun      = fs.Bool("dry-run", false, "report only; this is already the default, the flag exists to be explicit")
		limit       = fs.Int("limit", 0, "examine at most this many images (0 = all)")
		class       = fs.String("class", "", "only these classes, comma-separated: avatar, banner, logo, poster, cover")
		concurrency = fs.Int("concurrency", 1, fmt.Sprintf("images processed at once (1-%d); every decode shares one memory budget", imagebackfill.MaxConcurrency))
		ipfsAck     = fs.Bool("ipfs-mirror-acknowledged", false, "allow --apply while the IPFS mirror is enabled: the mirror is NOT told about rewritten images and keeps pinning the old bytes")
		timeout     = fs.Duration("timeout", 6*time.Hour, "abandon the run after this long")
	)
	if err := fs.Parse(args); err != nil {
		return normalizeImagesOptions{}, err
	}
	switch {
	case fs.NArg() > 0:
		return normalizeImagesOptions{}, fmt.Errorf("takes no positional arguments (got %q)", fs.Arg(0))
	case *apply && *dryRun:
		return normalizeImagesOptions{}, errors.New("--apply and --dry-run contradict each other")
	case *limit < 0:
		return normalizeImagesOptions{}, errors.New("--limit must not be negative")
	case *concurrency < 1 || *concurrency > imagebackfill.MaxConcurrency:
		return normalizeImagesOptions{}, fmt.Errorf("--concurrency must be between 1 and %d", imagebackfill.MaxConcurrency)
	case *timeout <= 0:
		return normalizeImagesOptions{}, errors.New("--timeout must be positive")
	}
	o := normalizeImagesOptions{apply: *apply, limit: *limit, concurrency: *concurrency, timeout: *timeout, ipfsAck: *ipfsAck}
	if strings.TrimSpace(*class) != "" {
		o.classes = map[imagenorm.Class]bool{}
		for _, name := range strings.Split(*class, ",") {
			c, ok := imagebackfill.ClassByName(name)
			if !ok {
				return normalizeImagesOptions{}, fmt.Errorf("unknown --class %q", strings.TrimSpace(name))
			}
			o.classes[c] = true
		}
	}
	return o, nil
}

// checkIPFSMirror refuses --apply while the IPFS mirror is on. The upload path
// tells the mirror about a replaced image (ipfsmirror's replaced-image hooks);
// this command cannot without the whole server, and Service.Reconcile only
// re-arms FAILED pins, so a rewritten image would stay pinned under its old
// bytes and CID. Silent divergence is worse than a refusal, so the operator
// must say they accept it.
func checkIPFSMirror(o normalizeImagesOptions, ipfsEnabled, ipfsPrivate bool) error {
	if !o.apply || o.ipfsAck || (!ipfsEnabled && !ipfsPrivate) {
		return nil
	}
	return errors.New("the IPFS mirror is enabled and this command does not tell it about rewritten images " +
		"(it would keep pinning the old bytes); re-run with --ipfs-mirror-acknowledged to accept that, or disable the mirror for the run")
}

// runNormalizeImages executes the subcommand and returns the process exit code.
func runNormalizeImages(args []string, stdout, stderr io.Writer) int {
	o, err := parseNormalizeImagesFlags(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(stderr, "normalize-images: %v\nusage: api %s\n", err, normalizeImagesUsage)
		}
		return 1
	}
	// SIGINT/SIGTERM stop the run BETWEEN images: the one in flight finishes
	// consistently, the summary is printed, and a re-run skips finished work.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	// The FULL config, as verify-blobs: normalising the wrong bucket would be
	// worse than not running.
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "normalize-images: configuration is not usable: %v\n", err)
		return 1
	}
	if err := checkIPFSMirror(o, cfg.IPFSEnabled, cfg.IPFSMirrorPrivate); err != nil {
		fmt.Fprintf(stderr, "normalize-images: %v\n", err)
		return 1
	}
	db, err := store.New(ctx, cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintf(stderr, "normalize-images: the database is unreachable: %v\n", err)
		return 1
	}
	defer db.Close()
	// verifyBlobsBackend, not buildStorageBackend: this must never CREATE a
	// bucket, and a typo'd one must fail loudly instead of reading as empty.
	blobs, err := verifyBlobsBackend(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "normalize-images: the media store is unreachable: %v\n", err)
		return 1
	}

	rep, err := imagebackfill.Run(ctx, imagebackfill.Config{
		Apply: o.apply, Concurrency: o.concurrency, Limit: o.limit, Classes: o.classes,
		OpTimeout: 2 * time.Minute,
	}, imagebackfill.Deps{
		Blobs:   blobs,
		Sources: imagebackfill.Sources(db.Queries(), settingsversion.BumpFunc(db.Queries())),
	})
	fmt.Fprintf(stdout, "%s\n", storageLabel(cfg))
	fmt.Fprint(stdout, rep.Text())
	if err != nil {
		fmt.Fprintf(stderr, "normalize-images: %v\n", err)
		return 1
	}
	if rep.Interrupted {
		return 1
	}
	if n := len(rep.Leftovers); n > 0 {
		// Not a failure of the run, but an operator reading only the last
		// lines must not miss objects nothing will ever sweep.
		fmt.Fprintf(stderr, "normalize-images: %d superseded object(s) were left in the store (listed above); remove them by hand\n", n)
	}
	if n := rep.Errors(); n > 0 {
		fmt.Fprintf(stderr, "normalize-images: %d image(s) hit an operational failure (see the log); re-run to retry them\n", n)
		return 1
	}
	return 0
}
