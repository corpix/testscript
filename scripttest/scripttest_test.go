// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package scripttest_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
	"git.tatikoma.dev/corpix/testscript/scripttest"
)

func TestAll(t *testing.T) {
	ctx := context.Background()
	engine := &script.Engine{
		Conds: scripttest.DefaultConds(),
		Cmds:  scripttest.DefaultCmds(),
		Quiet: !testing.Verbose(),
	}
	env := os.Environ()
	scripttest.Test(t, ctx, engine, env, "testdata/*.txt")
}

// TestNegatedSkipStopsTheScript pins that the skip outcome is terminal: under
// a '!' prefix it is still a skip, not an expected failure to continue past.
func TestNegatedSkipStopsTheScript(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := &script.Engine{
			Conds: scripttest.DefaultConds(),
			Cmds:  scripttest.DefaultCmds(),
		}
		s, err := script.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		scripttest.Run(t, engine, s, "inline.txt", strings.NewReader("! skip reason\nstop\n"))
		if !t.Skipped() {
			t.Errorf("negated skip did not skip the test")
		}
	})
}
