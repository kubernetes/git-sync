/*
Copyright 2026 The Kubernetes Authors All rights reserved.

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
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

func TestCredentialFlagParseErrorDoesNotLeakValue(t *testing.T) {
	secret := "SENTINEL_PAT"
	raw := `{"url":"https://example.test","username":"u","password":"` + secret + `",}`

	orig := pflag.CommandLine
	pflag.CommandLine = pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
	defer func() { pflag.CommandLine = orig }()

	creds := pflagCredentialSlice("credential", "", "credentials")
	if err := pflag.CommandLine.Parse([]string{"--credential=" + raw}); err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}

	err := parseCredentialFlag(pflag.CommandLine)
	if err == nil {
		t.Fatal("expected a decode error")
	}
	if !strings.Contains(err.Error(), "credential 0") || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked password: %v", err)
	}
	if len(*creds) != 0 {
		t.Fatalf("bad credentials: %#v", *creds)
	}
}

func TestCredentialFlagDecode(t *testing.T) {
	cases := []struct {
		name string
		def  string
		args []string
		want []credential
	}{{
		name: "empty",
		want: []credential{},
	}, {
		name: "object",
		args: []string{`--credential={"url":"https://a","username":"u","password":"p"}`},
		want: []credential{{URL: "https://a", Username: "u", Password: "p"}},
	}, {
		name: "list",
		args: []string{`--credential=[{"url":"https://a","username":"u","password":"p"},{"url":"https://b","username":"u","password-file":"/f"}]`},
		want: []credential{
			{URL: "https://a", Username: "u", Password: "p"},
			{URL: "https://b", Username: "u", PasswordFile: "/f"},
		},
	}, {
		name: "repeated",
		args: []string{
			`--credential={"url":"https://a","username":"u","password":"p"}`,
			`--credential={"url":"https://b","username":"u","password-file":"/f"}`,
		},
		want: []credential{
			{URL: "https://a", Username: "u", Password: "p"},
			{URL: "https://b", Username: "u", PasswordFile: "/f"},
		},
	}, {
		name: "environment default",
		def:  `{"url":"https://default","username":"d","password":"p"}`,
		want: []credential{{URL: "https://default", Username: "d", Password: "p"}},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := pflag.CommandLine
			pflag.CommandLine = pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
			defer func() { pflag.CommandLine = orig }()

			creds := pflagCredentialSlice("credential", tc.def, "credentials")
			if err := pflag.CommandLine.Parse(tc.args); err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if err := parseCredentialFlag(pflag.CommandLine); err != nil {
				t.Fatalf("unexpected decode error: %v", err)
			}
			if !reflect.DeepEqual(*creds, tc.want) {
				t.Errorf("bad credentials:\n\texpected: %#v\n\t     got: %#v", tc.want, *creds)
			}
		})
	}
}

func TestCredentialFlagDecodeErrorNamesEntry(t *testing.T) {
	secret := "SENTINEL_PAT"

	orig := pflag.CommandLine
	pflag.CommandLine = pflag.NewFlagSet("git-sync", pflag.ContinueOnError)
	defer func() { pflag.CommandLine = orig }()

	_ = pflagCredentialSlice("credential", "", "credentials")
	args := []string{
		`--credential={"url":"https://a","username":"u","password":"p"}`,
		`--credential={"url":"https://b","username":"u","password":"` + secret + `"`,
	}
	if err := pflag.CommandLine.Parse(args); err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}

	err := parseCredentialFlag(pflag.CommandLine)
	if err == nil {
		t.Fatal("expected a decode error")
	}
	if !strings.Contains(err.Error(), "credential 1") {
		t.Fatalf("error should name the bad entry: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked password: %v", err)
	}
}
