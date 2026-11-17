/*
Copyright 2015 The Kubernetes Authors All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/spf13/pflag"
	"go.uber.org/goleak"

	"k8s.io/git-sync/pkg/logging"
)

func TestHideEnvDefault(t *testing.T) {
	secret := "https://user:REPOPAT_xyz789@github.com/o/r.git"
	cred := `[{"username":"bot","password":"SENTINEL_PAT"}]`
	t.Setenv("GITSYNC_REPO", secret)
	t.Setenv("GITSYNC_CREDENTIAL", cred)
	t.Setenv("GIT_ASKPASS_URL", "")

	fs := pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
	fs.String("repo", secret, "the git repository to sync")
	fs.String("credential", cred, "credentials")
	fs.String("askpass-url", "", "askpass")
	fs.String("ref", "HEAD", "the git revision")

	hideEnvDefault(fs, "repo", "GITSYNC_REPO", "GIT_SYNC_REPO")
	hideEnvDefault(fs, "credential", "GITSYNC_CREDENTIAL")
	hideEnvDefault(fs, "askpass-url", "GITSYNC_ASKPASS_URL", "GIT_SYNC_ASKPASS_URL", "GIT_ASKPASS_URL")
	hideEnvDefault(fs, "missing", "GITSYNC_REPO")

	if got := fs.Lookup("repo").DefValue; got != "<set from environment>" {
		t.Fatalf("repo DefValue = %q", got)
	}
	if got := fs.Lookup("credential").DefValue; got != "<set from environment>" {
		t.Fatalf("credential DefValue = %q", got)
	}
	if got := fs.Lookup("askpass-url").DefValue; got != "" {
		t.Fatalf("empty askpass env was treated as set: %q", got)
	}
	if got := fs.Lookup("ref").DefValue; got != "HEAD" {
		t.Fatalf("unrelated flag rewritten: %q", got)
	}

	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	gotRepo, err := fs.GetString("repo")
	if err != nil {
		t.Fatal(err)
	}
	if gotRepo != secret {
		t.Fatalf("repo value = %q, want the env default kept", gotRepo)
	}

	usage := fs.FlagUsages()
	if strings.Contains(usage, "REPOPAT") || strings.Contains(usage, "SENTINEL_PAT") {
		t.Fatalf("usage leaked a secret:\n%s", usage)
	}
	if !strings.Contains(usage, "<set from environment>") {
		t.Fatalf("usage missing placeholder:\n%s", usage)
	}

	// credential's zero value stringifies as "[]", which must stay visible
	// when the env var is unset.
	bare := pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
	bare.String("credential", "[]", "credentials")
	hideEnvDefault(bare, "credential", "GITSYNC_CREDENTIAL_UNSET")
	if got := bare.Lookup("credential").DefValue; got != "[]" {
		t.Fatalf("unset credential DefValue = %q", got)
	}
}

func TestMakeAbsPath(t *testing.T) {
	cases := []struct {
		path string
		root string
		exp  string
	}{{
		path: "", root: "", exp: "",
	}, {
		path: "", root: "/root", exp: "",
	}, {
		path: "path", root: "/root", exp: "/root/path",
	}, {
		path: "p/a/t/h", root: "/root", exp: "/root/p/a/t/h",
	}, {
		path: "/path", root: "/root", exp: "/path",
	}, {
		path: "/p/a/t/h", root: "/root", exp: "/p/a/t/h",
	}}

	for _, tc := range cases {
		res := makeAbsPath(tc.path, absPath(tc.root))
		if res.String() != tc.exp {
			t.Errorf("expected: %q, got: %q", tc.exp, res)
		}
	}
}

func TestWorktreePath(t *testing.T) {
	testCases := []absPath{
		"",
		"/",
		"//",
		"/dir",
		"/dir/",
		"/dir//",
		"/dir/sub",
		"/dir/sub/",
		"/dir//sub",
		"/dir//sub/",
		"dir",
		"dir/sub",
	}

	for _, tc := range testCases {
		if want, got := tc, worktree(tc).Path(); want != got {
			t.Errorf("expected %q, got %q", want, got)
		}
	}
}

func TestWorktreeHash(t *testing.T) {
	testCases := []struct {
		in  worktree
		exp string
	}{{
		in:  "",
		exp: "",
	}, {
		in:  "/",
		exp: "",
	}, {
		in:  "/one",
		exp: "one",
	}, {
		in:  "/one/two",
		exp: "two",
	}, {
		in:  "/one/two/",
		exp: "two",
	}, {
		in:  "/one//two",
		exp: "two",
	}}

	for _, tc := range testCases {
		if want, got := tc.exp, tc.in.Hash(); want != got {
			t.Errorf("%q: expected %q, got %q", tc.in, want, got)
		}
	}
}

func TestManualHasNoTabs(t *testing.T) {
	if strings.Contains(manual, "\t") {
		t.Fatal("the manual text contains a tab")
	}
}

func TestParseGitConfigs(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		expect []keyVal
		fail   bool
	}{{
		name:   "empty",
		input:  ``,
		expect: []keyVal{},
	}, {
		name:   "one-pair",
		input:  `k:v`,
		expect: []keyVal{keyVal{"k", "v"}},
	}, {
		name:   "one-pair-qkey",
		input:  `"k":v`,
		expect: []keyVal{keyVal{"k", "v"}},
	}, {
		name:   "one-pair-qval",
		input:  `k:"v"`,
		expect: []keyVal{keyVal{"k", "v"}},
	}, {
		name:   "one-pair-qkey-qval",
		input:  `"k":"v"`,
		expect: []keyVal{keyVal{"k", "v"}},
	}, {
		name:   "multi-pair",
		input:  `k1:v1,"k2":v2,k3:"v3","k4":"v4"`,
		expect: []keyVal{{"k1", "v1"}, {"k2", "v2"}, {"k3", "v3"}, {"k4", "v4"}},
	}, {
		name:  "garbage",
		input: `abc123`,
		fail:  true,
	}, {
		name:   "key-section-var",
		input:  `sect.var:v`,
		expect: []keyVal{keyVal{"sect.var", "v"}},
	}, {
		name:   "key-section-subsection-var",
		input:  `sect.sub.var:v`,
		expect: []keyVal{keyVal{"sect.sub.var", "v"}},
	}, {
		name:   "key-subsection-with-space",
		input:  `k.sect.sub section:v`,
		expect: []keyVal{keyVal{"k.sect.sub section", "v"}},
	}, {
		name:   "key-subsection-with-escape",
		input:  `k.sect.sub\tsection:v`,
		expect: []keyVal{keyVal{"k.sect.sub\\tsection", "v"}},
	}, {
		name:   "key-subsection-with-comma",
		input:  `k.sect.sub,section:v`,
		expect: []keyVal{keyVal{"k.sect.sub,section", "v"}},
	}, {
		name:   "qkey-subsection-with-space",
		input:  `"k.sect.sub section":v`,
		expect: []keyVal{keyVal{"k.sect.sub section", "v"}},
	}, {
		name:   "qkey-subsection-with-escapes",
		input:  `"k.sect.sub\t\n\\section":v`,
		expect: []keyVal{keyVal{"k.sect.sub\t\n\\section", "v"}},
	}, {
		name:   "qkey-subsection-with-comma",
		input:  `"k.sect.sub,section":v`,
		expect: []keyVal{keyVal{"k.sect.sub,section", "v"}},
	}, {
		name:   "qkey-subsection-with-colon",
		input:  `"k.sect.sub:section":v`,
		expect: []keyVal{keyVal{"k.sect.sub:section", "v"}},
	}, {
		name:  "invalid-qkey",
		input: `"k\xk":v"`,
		fail:  true,
	}, {
		name:   "val-spaces",
		input:  `k1:v 1,k2:v 2`,
		expect: []keyVal{{"k1", "v 1"}, {"k2", "v 2"}},
	}, {
		name:   "qval-spaces",
		input:  `k1:" v 1 ",k2:" v 2 "`,
		expect: []keyVal{{"k1", " v 1 "}, {"k2", " v 2 "}},
	}, {
		name:   "mix-val-qval",
		input:  `k1:v 1,k2:" v 2 "`,
		expect: []keyVal{{"k1", "v 1"}, {"k2", " v 2 "}},
	}, {
		name:  "garbage-after-qval",
		input: `k1:"v1"x,k2:"v2"`,
		fail:  true,
	}, {
		name:   "dangling-comma",
		input:  `k1:"v1",k2:"v2",`,
		expect: []keyVal{{"k1", "v1"}, {"k2", "v2"}},
	}, {
		name:   "val-with-escapes",
		input:  `k1:v\n\t\\\"\,1`,
		expect: []keyVal{{"k1", "v\n\t\\\",1"}},
	}, {
		name:   "qval-with-escapes",
		input:  `k1:"v\n\t\\\"\,1"`,
		expect: []keyVal{{"k1", "v\n\t\\\",1"}},
	}, {
		name:   "qval-with-comma",
		input:  `k1:"v,1"`,
		expect: []keyVal{{"k1", "v,1"}},
	}, {
		name:  "qkey-missing-close",
		input: `"k1:v1`,
		fail:  true,
	}, {
		name:  "qval-missing-close",
		input: `k1:"v1`,
		fail:  true,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t)

			kvs, err := parseGitConfigs(tc.input)
			if err != nil && !tc.fail {
				t.Errorf("unexpected error: %v", err)
			}
			if err == nil && tc.fail {
				t.Errorf("unexpected success")
			}
			if !reflect.DeepEqual(kvs, tc.expect) {
				t.Errorf("bad result:\n\texpected: %#v\n\t     got: %#v", tc.expect, kvs)
			}
		})
	}
}

func TestParseGitConfigList(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		expect funcr.PseudoStruct
	}{{
		name:   "empty",
		input:  "",
		expect: funcr.PseudoStruct{},
	}, {
		name:   "one-pair",
		input:  "k\nv\x00",
		expect: funcr.PseudoStruct{"k", "v"},
	}, {
		name:   "no-trailing-nul",
		input:  "k\nv",
		expect: funcr.PseudoStruct{"k", "v"},
	}, {
		name:   "empty-value",
		input:  "k\n\x00",
		expect: funcr.PseudoStruct{"k", ""},
	}, {
		name:   "multi-line-value",
		input:  "k\nline1\nline2\x00",
		expect: funcr.PseudoStruct{"k", "line1\nline2"},
	}, {
		// `git config list -z` prints a key with no value (e.g. a bare `key`
		// line, which git treats as boolean true) without a newline.
		name:   "no-value",
		input:  "k\x00",
		expect: funcr.PseudoStruct{"k", nil},
	}, {
		name:   "multiple",
		input:  "core.bare\nfalse\x00demo.bare\x00demo.empty\n\x00demo.multi\nline1\nline2\x00",
		expect: funcr.PseudoStruct{"core.bare", "false", "demo.bare", nil, "demo.empty", "", "demo.multi", "line1\nline2"},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kvs := parseGitConfigList(tc.input)
			if !reflect.DeepEqual(kvs, tc.expect) {
				t.Errorf("bad result:\n\texpected: %#v\n\t     got: %#v", tc.expect, kvs)
			}
		})
	}
}

func TestLogSafeFlagsRedactsAskPassURL(t *testing.T) {
	cases := []struct {
		name    string
		def     string
		args    []string
		verbose int
	}{{
		name: "changed flag",
		args: []string{"--askpass-url=https://vault.example.test/api/creds?token=TOKEN"},
	}, {
		name:    "unchanged value from environment",
		def:     "https://vault.example.test/api/creds?token=TOKEN",
		verbose: 4,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
			fs.String("askpass-url", tc.def, "askpass endpoint")

			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expect := []string{"--askpass-url=" + redactedString}
			if got := logSafeFlags(fs, tc.verbose); !reflect.DeepEqual(got, expect) {
				t.Errorf("bad result:\n\texpected: %#v\n\t     got: %#v", expect, got)
			}
		})
	}
}

func TestRedactGitConfigKey(t *testing.T) {
	cases := []struct {
		name   string
		key    string
		expect string
	}{{
		name:   "plain",
		key:    "core.bare",
		expect: "core.bare",
	}, {
		name:   "url-with-password",
		key:    "url.https://user:TOKEN@example.com/.insteadOf",
		expect: "url.https://user:REDACTED@example.com/.insteadOf",
	}, {
		name:   "push-instead-of",
		key:    "url.https://user:TOKEN@example.com/.pushInsteadOf",
		expect: "url.https://user:REDACTED@example.com/.pushInsteadOf",
	}, {
		name:   "url-without-password",
		key:    "url.https://example.com/.insteadOf",
		expect: "url.https://example.com/.insteadOf",
	}, {
		name:   "not-a-url-key",
		key:    "http.extraHeader",
		expect: "http.extraHeader",
	}, {
		name:   "http-url-subsection",
		key:    "http.https://user:TOKEN@example.com/.extraHeader",
		expect: "http.https://user:REDACTED@example.com/.extraHeader",
	}, {
		name:   "credential-url-subsection",
		key:    "credential.https://user:TOKEN@example.com/.helper",
		expect: "credential.https://user:REDACTED@example.com/.helper",
	}, {
		name:   "malformed-url",
		key:    "url.https://user:p%zz@example.com/.insteadOf",
		expect: "url.https://user:REDACTED@example.com/.insteadOf",
	}, {
		name:   "no-subsection",
		key:    "url.insteadOf",
		expect: "url.insteadOf",
	}, {
		name:   "proxy-key",
		key:    "remote.origin.proxy",
		expect: "remote.origin.proxy",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactGitConfigKey(tc.key); got != tc.expect {
				t.Errorf("bad result:\n\texpected: %q\n\t     got: %q", tc.expect, got)
			}
		})
	}
}

func TestCallAskPassURLDoesNotLeakURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := srv.URL + "/creds?token=TOKEN"
	srv.Close()

	cases := []struct {
		name            string
		authURL         string
		wantErrContains string
	}{{
		name:            "endpoint unreachable",
		authURL:         unreachableURL,
		wantErrContains: "can't access auth URL",
	}, {
		name:            "malformed URL",
		authURL:         "http://example.test/%zz?token=TOKEN",
		wantErrContains: "can't create auth request",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			git := &repoSync{
				authURL: tc.authURL,
				log:     logging.New(t.TempDir(), "", 0),
			}

			err := git.CallAskPassURL(context.Background())
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("error = %q, want it to contain %q", err, tc.wantErrContains)
			}
			if strings.Contains(err.Error(), "TOKEN") {
				t.Errorf("error leaks the askpass URL: %v", err)
			}
		})
	}
}

func TestRedactGitConfigValue(t *testing.T) {
	cases := []struct {
		name   string
		key    string
		val    string
		expect string
	}{{
		name:   "plain",
		key:    "core.bare",
		val:    "false",
		expect: "false",
	}, {
		name:   "extra-header",
		key:    "http.extraHeader",
		val:    "Authorization: Basic TOKEN",
		expect: redactedString,
	}, {
		name:   "per-url-extra-header",
		key:    "http.https://example.com/.extraHeader",
		val:    "PRIVATE-TOKEN: TOKEN",
		expect: redactedString,
	}, {
		name:   "instead-of",
		key:    "url.https://example.com/.insteadOf",
		val:    "https://user:TOKEN@example.com/",
		expect: "https://user:REDACTED@example.com/",
	}, {
		name:   "empty-extra-header",
		key:    "http.extraHeader",
		val:    "",
		expect: redactedString,
	}, {
		name:   "proxy",
		key:    "http.proxy",
		val:    "http://user:TOKEN@proxy.example.com:8080",
		expect: "http://user:REDACTED@proxy.example.com:8080",
	}, {
		name:   "remote-proxy",
		key:    "remote.origin.proxy",
		val:    "https://user:TOKEN@proxy.example.com/",
		expect: "https://user:REDACTED@proxy.example.com/",
	}, {
		name:   "malformed-instead-of",
		key:    "url.https://example.com/.insteadOf",
		val:    "https://user:p%zz@example.com/",
		expect: "https://user:REDACTED@example.com/",
	}, {
		name:   "credential-helper-inline",
		key:    "credential.helper",
		val:    "!f() { echo password=TOKEN; }; f",
		expect: redactedString,
	}, {
		name:   "credential-helper-command",
		key:    "credential.helper",
		val:    "cache --timeout 3600",
		expect: "cache --timeout 3600",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactGitConfigValue(tc.key, tc.val); got != tc.expect {
				t.Errorf("bad result:\n\texpected: %q\n\t     got: %q", tc.expect, got)
			}
		})
	}
}

func TestRedactGitConfigList(t *testing.T) {
	in := funcr.PseudoStruct{
		"http.extraHeader", "Authorization: Basic TOKEN",
		"core.bare", "false",
		"demo.bare", nil,
		"url.https://user:TOKEN@example.com/.insteadOf", "https://example.com/",
	}
	expect := funcr.PseudoStruct{
		"http.extraHeader", redactedString,
		"core.bare", "false",
		"demo.bare", nil,
		"url.https://user:REDACTED@example.com/.insteadOf", "https://example.com/",
	}
	if got := redactGitConfigList(in); !reflect.DeepEqual(got, expect) {
		t.Errorf("bad result:\n\texpected: %#v\n\t     got: %#v", expect, got)
	}
}

func TestRedactGitConfigsFlag(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		expect string
	}{{
		name:   "unparsable",
		in:     "key-without-value",
		expect: redactedString,
	}, {
		name:   "keep-plain",
		in:     `core.askPass:""`,
		expect: `core.askPass:""`,
	}, {
		name:   "quote-special-chars",
		in:     `"core.x":"a\"b\\c"`,
		expect: `core.x:"a\"b\\c"`,
	}, {
		name:   "redact-inline-credential-helper",
		in:     `credential.helper:"!echo TOKEN"`,
		expect: "credential.helper:REDACTED",
	}, {
		name:   "redact-extra-header",
		in:     `http.extraHeader:Authorization: Basic TOKEN,core.bare:false`,
		expect: "http.extraHeader:REDACTED,core.bare:false",
	}, {
		name:   "redact-url-key",
		in:     `"url.https://user:TOKEN@example.com/.insteadOf":"https://example.com/"`,
		expect: `"url.https://user:REDACTED@example.com/.insteadOf":"https://example.com/"`,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactGitConfigsFlag(tc.in); got != tc.expect {
				t.Errorf("bad result:\n\texpected: %q\n\t     got: %q", tc.expect, got)
			}
		})
	}
}

func TestLogSafeFlagsRedactsGitConfig(t *testing.T) {
	fs := pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
	fs.String("git-config", "", "additional git config")
	fs.StringArray("git-config-add", nil, "one additional git config")
	fs.String("repo", "", "the repo")

	err := fs.Parse([]string{
		"--git-config=http.extraHeader:Authorization: Basic TOKEN",
		"--git-config-add=core.bare:false",
		`--git-config-add="url.https://user:TOKEN@example.com/.insteadOf":"https://example.com/"`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expect := []string{
		"--git-config=http.extraHeader:" + redactedString,
		`--git-config-add=[core.bare:false,"url.https://user:REDACTED@example.com/.insteadOf":"https://example.com/"]`,
	}
	if got := logSafeFlags(fs, 5); !reflect.DeepEqual(got, expect) {
		t.Errorf("bad result:\n\texpected: %#v\n\t     got: %#v", expect, got)
	}
}
func TestDirIsEmpty(t *testing.T) {
	root := absPath(t.TempDir())

	// Brand new should be empty.
	if empty, err := dirIsEmpty(root); err != nil {
		t.Fatalf("unexpected error: %v", err)
	} else if !empty {
		t.Errorf("expected %q to be deemed empty", root)
	}

	// Holding normal files should not be empty.
	dir := root.Join("files")
	if err := os.Mkdir(dir.String(), 0755); err != nil {
		t.Fatalf("failed to make a temp subdir: %v", err)
	}
	for _, file := range []string{"a", "b", "c"} {
		path := filepath.Join(dir.String(), file)
		if err := os.WriteFile(path, []byte{}, 0755); err != nil {
			t.Fatalf("failed to write a file: %v", err)
		}
		if empty, err := dirIsEmpty(dir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		} else if empty {
			t.Errorf("expected %q to be deemed not-empty", dir)
		}
	}

	// Holding dot-files should not be empty.
	dir = root.Join("dot-files")
	if err := os.Mkdir(dir.String(), 0755); err != nil {
		t.Fatalf("failed to make a temp subdir: %v", err)
	}
	for _, file := range []string{".a", ".b", ".c"} {
		path := dir.Join(file)
		if err := os.WriteFile(path.String(), []byte{}, 0755); err != nil {
			t.Fatalf("failed to write a file: %v", err)
		}
		if empty, err := dirIsEmpty(dir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		} else if empty {
			t.Errorf("expected %q to be deemed not-empty", dir)
		}
	}

	// Holding dirs should not be empty.
	dir = root.Join("dirs")
	if err := os.Mkdir(dir.String(), 0755); err != nil {
		t.Fatalf("failed to make a temp subdir: %v", err)
	}
	for _, subdir := range []string{"a", "b", "c"} {
		path := filepath.Join(dir.String(), subdir)
		if err := os.Mkdir(path, 0755); err != nil {
			t.Fatalf("failed to make a subdir: %v", err)
		}
		if empty, err := dirIsEmpty(dir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		} else if empty {
			t.Errorf("expected %q to be deemed not-empty", dir)
		}
	}

	// Test error path.
	if _, err := dirIsEmpty(root.Join("does-not-exist")); err == nil {
		t.Errorf("unexpected success for non-existent dir")
	}
}

func TestRemoveDirContents(t *testing.T) {
	root := absPath(t.TempDir())

	// Brand new should be empty.
	if empty, err := dirIsEmpty(root); err != nil {
		t.Fatalf("unexpected error: %v", err)
	} else if !empty {
		t.Errorf("expected %q to be deemed empty", root)
	}

	// Test removal.
	if err := removeDirContents(root, nil); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	// Populate the dir.
	for _, file := range []string{"f1", "f2", ".f3", ".f4"} {
		path := root.Join(file)
		if err := os.WriteFile(path.String(), []byte{}, 0755); err != nil {
			t.Fatalf("failed to write a file: %v", err)
		}
	}
	for _, subdir := range []string{"d1", "d2", "d3"} {
		path := root.Join(subdir)
		if err := os.Mkdir(path.String(), 0755); err != nil {
			t.Fatalf("failed to make a subdir: %v", err)
		}
	}

	// It should be deemed not-empty
	if empty, err := dirIsEmpty(root); err != nil {
		t.Fatalf("unexpected error: %v", err)
	} else if empty {
		t.Errorf("expected %q to be deemed not-empty", root)
	}

	// Test removal.
	if err := removeDirContents(root, nil); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	// Test error path.
	if err := removeDirContents(root.Join("does-not-exist"), nil); err == nil {
		t.Errorf("unexpected success for non-existent dir")
	}
}

func TestTouch(t *testing.T) {
	root := absPath(t.TempDir())

	// Make a dir and get info.
	dirPath := root.Join("dir")
	if err := os.MkdirAll(dirPath.String(), 0755); err != nil {
		t.Fatalf("can't create dir: %v", err)
	}

	// Make a file and get info.
	filePath := root.Join("file")
	if file, err := os.Create(filePath.String()); err != nil {
		t.Fatalf("can't create file: %v", err)
	} else {
		file.Close()
	}

	// Make sure a newfile does not exist.
	newfilePath := root.Join("newfile")
	if fi, err := os.Stat(newfilePath.String()); err == nil {
		t.Fatalf("unexpected newfile: %v", fi)
	} else if !os.IsNotExist(err) {
		t.Fatalf("can't stat newfile: %v", err)
	}

	time.Sleep(500 * time.Millisecond)
	stamp := time.Now()
	time.Sleep(100 * time.Millisecond)

	if err := touch(dirPath); err != nil {
		t.Fatalf("touch(dir) failed: %v", err)
	}
	if dirInfo, err := os.Stat(dirPath.String()); err != nil {
		t.Fatalf("can't stat dir: %v", err)
	} else if !dirInfo.IsDir() {
		t.Errorf("touch(dir) is no longer a dir: %v", dirInfo)
	} else if !dirInfo.ModTime().After(stamp) {
		t.Errorf("touch(dir) mtime %v is not after %v", dirInfo.ModTime(), stamp)
	}

	if err := touch(filePath); err != nil {
		t.Fatalf("touch(file) failed: %v", err)
	}
	if fileInfo, err := os.Stat(filePath.String()); err != nil {
		t.Fatalf("can't stat file: %v", err)
	} else if fileInfo.IsDir() {
		t.Errorf("touch(file) is no longer a file: %v", fileInfo)
	} else if !fileInfo.ModTime().After(stamp) {
		t.Errorf("touch(file) mtime %v is not after %v", fileInfo.ModTime(), stamp)
	}

	if err := touch(newfilePath); err != nil {
		t.Fatalf("touch(newfile) failed: %v", err)
	}
	if newfileInfo, err := os.Stat(newfilePath.String()); err != nil {
		t.Fatalf("can't stat newfile: %v", err)
	} else if newfileInfo.IsDir() {
		t.Errorf("touch(newfile) is not a file: %v", newfileInfo)
	} else if !newfileInfo.ModTime().After(stamp) {
		t.Errorf("touch(newfile) mtime %v is not after %v", newfileInfo.ModTime(), stamp)
	}
}

func TestHasGitLockFile(t *testing.T) {
	testCases := map[string]struct {
		inputFilePath  []string
		expectLockFile bool
	}{
		"missing .git directory": {
			expectLockFile: false,
		},
		"has git directory but no lock files": {
			inputFilePath:  []string{".git", "HEAD"},
			expectLockFile: false,
		},
		"shallow.lock file": {
			inputFilePath:  []string{".git", "shallow.lock"},
			expectLockFile: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			root := absPath(t.TempDir())

			if len(tc.inputFilePath) > 0 {
				if err := touch(root.Join(tc.inputFilePath...)); err != nil {
					t.Fatal(err)
				}
			}

			lockFile, err := hasGitLockFile(root)
			if err != nil {
				t.Fatal(err)
			}
			hasLock := len(lockFile) > 0
			if hasLock != tc.expectLockFile {
				t.Fatalf("expected hasGitLockFile to return %v, but got %v", tc.expectLockFile, hasLock)
			}
		})
	}
}
