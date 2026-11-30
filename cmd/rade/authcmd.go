package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/enzzc/rade/internal/auth"
	"github.com/enzzc/rade/internal/storage"
)

func runToken(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("token", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "usage: rade token [user]\n\nPrints a new random token and the auth.json entry for it. Give the token\nto the user (docker login -u user); put the entry in auth.json.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	user := fs.Arg(0)
	if user == "" {
		user = "USER"
	}
	tok := auth.NewToken()
	_, err := fmt.Fprintf(out, "token: %s\n\nauth.json entry (rights to adjust):\n  %q: {\"token_sha256\": %q, \"pull\": [\"*\"]}\n",
		tok, user, auth.HashToken(tok))
	return err
}

func runAuth(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	fs := flag.NewFlagSet("auth", flag.ContinueOnError)
	set := fs.String("set", "", "validate this file and upload it as auth.json")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "usage: rade auth [-set FILE]\n\nPrints the bucket's auth.json, or replaces it. rade serve picks up a new\none within a minute.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openS3(getenv)
	if err != nil {
		return err
	}
	if *set != "" {
		data, err := os.ReadFile(*set)
		if err != nil {
			return err
		}
		if _, err := auth.Parse(data); err != nil {
			return err
		}
		if err := s.Put(ctx, auth.Key, data, "application/json"); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "auth.json uploaded")
		return err
	}
	data, _, err := storage.ReadAll(ctx, s, auth.Key)
	if errors.Is(err, storage.ErrNotFound) {
		return errors.New("no auth.json in the bucket; write one and upload it with rade auth -set FILE")
	}
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}
