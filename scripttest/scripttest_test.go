// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package scripttest_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"rsc.io/script"
	"rsc.io/script/scripttest"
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

// TestNegatedSkipIsSwallowed documents a deficiency corrected by the
// classification commit: under a '!' prefix, the skip outcome is treated as an
// expected failure, so the script continues instead of skipping.
// deficient: corrected in the classification commit.
func TestNegatedSkipIsSwallowed(t *testing.T) {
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
		if t.Skipped() {
			t.Errorf("negated skip terminated the script; want it swallowed")
		}
	})
}
