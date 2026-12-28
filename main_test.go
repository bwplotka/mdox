// Copyright (c) Bartłomiej Płotka @bwplotka
// Licensed under the Apache License 2.0.

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/alecthomas/kingpin/v2"
	"github.com/bwplotka/mdox/pkg/extkingpin"
	"github.com/efficientgo/core/testutil"
	"github.com/go-kit/log"
)

func TestValidateAnchorDir(t *testing.T) {
	pwd, err := os.Getwd()
	testutil.Ok(t, err)

	// Consider parametrizing this.
	anchorDir, err := validateAnchorDir("", []string{})
	testutil.Ok(t, err)
	testutil.Equals(t, pwd, anchorDir)

	anchorDir, err = validateAnchorDir("/home", []string{})
	testutil.Ok(t, err)
	testutil.Equals(t, "/home", anchorDir)

	anchorDir, err = validateAnchorDir(".", []string{})
	testutil.Ok(t, err)
	testutil.Equals(t, pwd, anchorDir)

	_, err = validateAnchorDir("/root", []string{"/root/something.md", "/home/something/file.md", "/root/a/b/c/file.md"})
	testutil.NotOk(t, err)
	testutil.Equals(t, "anchorDir \"/root\" is not in path of provided file \"/home/something/file.md\"", err.Error())

	anchorDir, err = validateAnchorDir("/root", []string{"/root/something.md", "/root/something/file.md", "/root/a/b/c/file.md"})
	testutil.Ok(t, err)
	testutil.Equals(t, "/root", anchorDir)
}

func TestFmtLinkValidationConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	testutil.Ok(t, os.WriteFile("doc.md", []byte("# Example\n"), 0600))
	testutil.Ok(t, os.WriteFile("links.yaml", []byte("version: 1\n"), 0600))

	args := os.Args
	t.Cleanup(func() { os.Args = args })
	for _, tc := range []struct {
		flags   []string
		wantErr bool
	}{
		{[]string{"--check"}, false},
		{[]string{"--links.validate.config=version: 1"}, true},
		{[]string{"--check", "--links.validate.config-file=links.yaml"}, true},
		{[]string{"--links.validate.config="}, true},
		{[]string{"--no-links.validate", "--links.validate.config-file=missing.yaml"}, true},
		{[]string{"--links.validate", "--links.validate.config=version: 1"}, false},
		{[]string{"--links.validate.config-file=links.yaml", "-l"}, false},
	} {
		t.Run(strings.Join(tc.flags, " "), func(t *testing.T) {
			app := extkingpin.NewApp(kingpin.New("mdox", ""))
			registerFmt(t.Context(), app, new(string))
			os.Args = append([]string{"mdox", "fmt"}, tc.flags...)
			os.Args = append(os.Args, "doc.md")
			_, run := app.Parse()
			err := run(t.Context(), log.NewNopLogger())
			if tc.wantErr {
				testutil.NotOk(t, err)
				testutil.Assert(t, strings.Contains(err.Error(), "require --links.validate"), err)
				return
			}
			testutil.Ok(t, err)
		})
	}
}
