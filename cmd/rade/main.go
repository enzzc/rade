// Command rade is a private container registry that keeps everything in
// an S3 bucket.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/enzzc/rade/internal/probe"
	"github.com/enzzc/rade/internal/storage"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: rade <command> [flags]

commands:
  serve       run the registry
  token       make a token for a new user
  auth        show auth.json (-set FILE validates and uploads one)
  probe       check that the bucket supports everything rade needs
  lifecycle   show the bucket's lifecycle rules (-apply adds rade's)
  version     print the version

The bucket comes from the environment:
  RADE_S3_ENDPOINT     service URL, such as https://s3.example.com
  RADE_S3_REGION       region (default us-east-1)
  RADE_S3_BUCKET       bucket name
  RADE_S3_ACCESS_KEY   access key (or RADE_S3_ACCESS_KEY_FILE)
  RADE_S3_SECRET_KEY   secret key (or RADE_S3_SECRET_KEY_FILE)
  RADE_S3_PATH_STYLE   false for virtual-host addressing (default true)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout)
	stop()
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "rade:", err)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return flag.ErrHelp
	}
	switch cmd, args := args[0], args[1:]; cmd {
	case "serve":
		return runServe(ctx, args, getenv)
	case "token":
		return runToken(args, out)
	case "auth":
		return runAuth(ctx, args, getenv, out)
	case "probe":
		return runProbe(ctx, args, getenv, out)
	case "lifecycle":
		return runLifecycle(ctx, args, getenv, out)
	case "version":
		_, err := fmt.Fprintln(out, version)
		return err
	case "help", "-h", "-help", "--help":
		_, err := fmt.Fprint(out, usage)
		return err
	default:
		return fmt.Errorf("unknown command %q; run rade help", cmd)
	}
}

// s3ConfigFromEnv reads the bucket's location and credentials. Each key
// can also come from a file named by the variable with _FILE appended,
// which suits systemd credentials and Podman secrets.
func s3ConfigFromEnv(getenv func(string) string) (storage.S3Config, error) {
	cfg := storage.S3Config{
		Endpoint:  getenv("RADE_S3_ENDPOINT"),
		Region:    cmp.Or(getenv("RADE_S3_REGION"), "us-east-1"),
		Bucket:    getenv("RADE_S3_BUCKET"),
		PathStyle: true,
	}
	switch v := getenv("RADE_S3_PATH_STYLE"); strings.ToLower(v) {
	case "", "true", "1", "yes":
	case "false", "0", "no":
		cfg.PathStyle = false
	default:
		return cfg, fmt.Errorf("RADE_S3_PATH_STYLE=%q: want true or false", v)
	}
	var err error
	if cfg.AccessKey, err = secretFromEnv(getenv, "RADE_S3_ACCESS_KEY"); err != nil {
		return cfg, err
	}
	if cfg.SecretKey, err = secretFromEnv(getenv, "RADE_S3_SECRET_KEY"); err != nil {
		return cfg, err
	}
	var missing []string
	for _, v := range []struct{ name, value string }{
		{"RADE_S3_ENDPOINT", cfg.Endpoint},
		{"RADE_S3_BUCKET", cfg.Bucket},
		{"RADE_S3_ACCESS_KEY", cfg.AccessKey},
		{"RADE_S3_SECRET_KEY", cfg.SecretKey},
	} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return cfg, fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

// secretFromEnv returns the variable name, or the trimmed contents of the
// file name_FILE points to. Setting both is an error.
func secretFromEnv(getenv func(string) string, name string) (string, error) {
	v, file := getenv(name), getenv(name+"_FILE")
	switch {
	case v != "" && file != "":
		return "", fmt.Errorf("both %s and %s_FILE are set", name, name)
	case file != "":
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return v, nil
}

func openS3(getenv func(string) string) (*storage.S3, error) {
	cfg, err := s3ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	return storage.NewS3(cfg)
}

func runProbe(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "usage: rade probe\n\nWrites test objects under rade-probe/ in the bucket, checks what rade\nneeds, and deletes them. Exits 1 if any check fails.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openS3(getenv)
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range (&probe.Prober{}).Run(ctx, s) {
		line := fmt.Sprintf("%-4s  %s", r.Status, r.Check)
		if r.Detail != "" {
			line += ": " + r.Detail
		}
		if _, err := fmt.Fprintln(out, line); err != nil {
			return err
		}
		if r.Status == probe.Fail {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d check(s) failed", failed)
	}
	return nil
}

func runLifecycle(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	fs := flag.NewFlagSet("lifecycle", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "add rade's rule expiring abandoned uploads, keeping other rules")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "usage: rade lifecycle [-apply]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openS3(getenv)
	if err != nil {
		return err
	}
	if *apply {
		if err := s.SetLifecycleRule(ctx, storage.UploadsRule); err != nil {
			return err
		}
	}
	rules, err := s.Lifecycle(ctx)
	if err != nil {
		return err
	}
	var b strings.Builder
	if len(rules) == 0 {
		b.WriteString("no lifecycle rules\n")
	}
	for _, r := range rules {
		b.WriteString(describeRule(r) + "\n")
	}
	_, err = io.WriteString(out, b.String())
	return err
}

func describeRule(r storage.LifecycleRule) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: prefix %q", r.ID, r.Prefix)
	if r.ExpireDays > 0 {
		fmt.Fprintf(&b, ", expire after %d day(s)", r.ExpireDays)
	}
	if r.AbortDays > 0 {
		fmt.Fprintf(&b, ", abort uploads after %d day(s)", r.AbortDays)
	}
	if !r.Enabled {
		b.WriteString(" (disabled)")
	}
	return b.String()
}
