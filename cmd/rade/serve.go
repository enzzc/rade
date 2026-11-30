package main

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/enzzc/rade/internal/auth"
	"github.com/enzzc/rade/internal/registry"
	"github.com/enzzc/rade/internal/storage"
)

func runServe(ctx context.Context, args []string, getenv func(string) string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", cmp.Or(getenv("RADE_ADDR"), ":5000"), "listen address (env RADE_ADDR)")
	publicURL := fs.String("url", getenv("RADE_PUBLIC_URL"),
		"external base URL, such as https://registry.example.com (env RADE_PUBLIC_URL; default: from each request)")
	redirect := fs.Bool("redirect", getenv("RADE_REDIRECT") != "false",
		"send blob downloads to presigned bucket URLs (env RADE_REDIRECT=false turns it off)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "usage: rade serve [flags]\n\nServes the registry over plain HTTP: put a TLS proxy in front of it, or\nuse it on localhost, where docker and podman allow HTTP.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := s3ConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	store, err := storage.NewS3(cfg)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// Fail now, not on the first push, if the bucket is unreachable or the
	// keys are wrong.
	if _, err := store.Head(ctx, auth.Key); errors.Is(err, storage.ErrNotFound) {
		logger.Warn("no auth.json in the bucket yet: every request is denied until one is uploaded (see rade auth)")
	} else if err != nil {
		return fmt.Errorf("bucket: %w", err)
	}

	h := registry.New(registry.Config{
		Store:     store,
		Auth:      &auth.Loader{Store: store, TTL: time.Minute, Logger: logger},
		Signer:    auth.NewSigner(tokenKey(cfg.SecretKey)),
		PublicURL: *publicURL,
		Redirect:  *redirect,
		Logger:    logger,
	})
	srv := &http.Server{
		Addr:              *addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errc := make(chan error, 1)
	go func() {
		logger.Info("serving", "addr", *addr, "bucket", cfg.Bucket, "redirect", *redirect)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

// tokenKey derives the key that signs bearer tokens from the bucket's
// secret key: every instance has it already, so there is no key to
// distribute, and rotating the bucket key rotates this one.
func tokenKey(secret string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("rade bearer tokens v1"))
	return m.Sum(nil)
}
