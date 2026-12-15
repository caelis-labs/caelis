package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestR2PublisherImmutableObjects(t *testing.T) {
	for _, scenario := range []string{"fresh", "latest-retry", "prefixed-404", "no-such-key", "prefixed-no-such-key", "identical", "conflict", "denied", "prefixed-403", "race", "readback", "latest-readback"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			fixture := filepath.Join(dir, "fixture")
			remote := filepath.Join(dir, "remote")
			for _, path := range []string{bin, fixture, remote} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(path, data string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), mode); err != nil {
					t.Fatal(err)
				}
			}
			var sums strings.Builder
			for _, platform := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64", "windows_amd64", "windows_arm64"} {
				name := "caelis_0.79.1_" + platform + ".tar.gz"
				data := "archive-" + platform
				write(filepath.Join(fixture, name), data, 0600)
				fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256([]byte(data)), name)
				if scenario == "identical" || scenario == "conflict" {
					write(filepath.Join(remote, name), data, 0600)
				}
			}
			write(filepath.Join(fixture, "checksums.txt"), sums.String(), 0600)
			if scenario == "identical" {
				write(filepath.Join(remote, "checksums.txt"), sums.String(), 0600)
			}
			if scenario == "conflict" {
				write(filepath.Join(remote, "caelis_0.79.1_darwin_amd64.tar.gz"), "different", 0600)
			}
			write(filepath.Join(remote, "old-release"), "preserve", 0600)
			write(filepath.Join(dir, "publish_latest_to_r2.sh"), readWorkflow(t, "./publish_latest_to_r2.sh"), 0700)
			// Archive-format validation is independently tested. Keep this fixture focused
			// on the real publisher's immutable writes and pointer ordering.
			write(filepath.Join(dir, "verify_release_archives.sh"), "#!/usr/bin/env bash\nexit 0\n", 0700)
			write(filepath.Join(bin, "gh"), `#!/usr/bin/env bash
set -eu
if [[ "$1" == api ]]; then echo "$LATEST"; exit; fi
while [[ $# -gt 0 ]]; do
 if [[ "$1" == --dir ]]; then cp "${FIXTURE}/"* "$2/"; exit; fi
 shift
done
exit 1
`, 0700)
			write(filepath.Join(bin, "aws"), `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$CALLS"
kind="$1"; operation="$2"; shift 2
if [[ "$kind" == s3 ]]; then
 [[ "$operation" == cp ]] || exit 99
 src="$1"; dst="$2"
 if [[ "$src" == s3://* ]]; then
  cp "${REMOTE}/${src##*/}" "$dst"
  if [[ "$SCENARIO" == readback || ( "$SCENARIO" == latest-readback && "$src" == */latest.txt ) ]]; then echo bad >> "$dst"; fi
 else
  [[ "$dst" == s3://bucket/latest.txt ]] || exit 98
  cp "$src" "${REMOTE}/latest.txt"
 fi
 exit
fi
key= body= condition= query=
while [[ $# -gt 0 ]]; do
 case "$1" in
 --key) key="$2";; --body) body="$2";; --if-none-match) condition="$2";; --query) query="$2";;
 esac
 shift 2
done
path="${REMOTE}/${key##*/}"
if [[ "$operation" == head-object ]]; then
 prefix=
 if [[ "$SCENARIO" == prefixed-* ]]; then prefix='aws: [ERROR]: '; fi
 if [[ "$SCENARIO" == denied || "$SCENARIO" == prefixed-403 ]]; then
  echo "${prefix}An error occurred (403) when calling the HeadObject operation: Forbidden" >&2; exit 1
 fi
 if [[ ! -f "$path" ]]; then
  code=404
  if [[ "$SCENARIO" == *no-such-key ]]; then code=NoSuchKey; fi
  echo "${prefix}An error occurred (${code}) when calling the HeadObject operation: Not Found" >&2; exit 1
 fi
 if [[ "$query" == ContentLength ]]; then printf '%d\n' "$(wc -c < "$path")"; else echo '{}'; fi
elif [[ "$operation" == put-object ]]; then
 [[ "$condition" == '*' ]] || exit 97
 if [[ "$SCENARIO" == race ]]; then echo competitor > "$path"; fi
 [[ ! -e "$path" ]] || { echo 'PreconditionFailed' >&2; exit 1; }
 cp "$body" "$path"
else
 exit 96
fi
`, 0700)
			calls := filepath.Join(dir, "calls")
			const tag = "v0.79.1"
			publish := func(target, latest string) ([]byte, error) {
				cmd := exec.Command(testBash(t), filepath.Join(dir, "publish_latest_to_r2.sh"), target)
				cmd.Env = []string{
					"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
					"FIXTURE=" + fixture, "REMOTE=" + remote, "CALLS=" + calls,
					"SCENARIO=" + scenario, "LATEST=" + latest,
					"GITHUB_REPOSITORY=caelis-labs/caelis", "GH_TOKEN=fixture",
					"R2_BUCKET=bucket", "R2_ENDPOINT=https://example.invalid",
				}
				return cmd.CombinedOutput()
			}
			if scenario == "latest-retry" {
				// GitHub may catch up before npm's independent check or a later retry.
				// Only a successful R2 retry can satisfy the workflow dependency.
				for _, latest := range []string{"v0.79.0", "v0.79.2", ""} {
					output, err := publish(tag, latest)
					if npmOutput, npmErr := checkNpmLatest(t, tag, tag); npmErr != nil {
						t.Fatalf("second latest lookup should match: %v: %s", npmErr, npmOutput)
					}
					if err == nil || !strings.Contains(string(output), "publish-r2") {
						t.Errorf("R2 latest=%q, npm latest=%q: expected explicit R2 failure, got %v: %s", latest, tag, err, output)
					}
				}
				const prerelease = tag + "-rc.1"
				if output, err := publish(prerelease, tag); err != nil {
					t.Fatalf("prerelease should skip R2: %v: %s", err, output)
				}
				if output, err := checkNpmLatest(t, prerelease, tag); err != nil {
					t.Fatalf("prerelease npm blocked: %v: %s", err, output)
				}
				if _, err := os.Stat(calls); !os.IsNotExist(err) {
					t.Fatal("non-latest releases must leave R2 untouched")
				}
			}
			output, err := publish(tag, tag)
			wantSuccess := scenario == "fresh" || scenario == "latest-retry" || scenario == "identical" || scenario == "prefixed-404" || strings.HasSuffix(scenario, "no-such-key")
			if (err == nil) != wantSuccess {
				t.Fatalf("success=%v want %v: %v\n%s", err == nil, wantSuccess, err, output)
			}
			_, latestErr := os.Stat(filepath.Join(remote, "latest.txt"))
			if (latestErr == nil) != (wantSuccess || scenario == "latest-readback") {
				t.Fatalf("unexpected latest pointer state: %v", latestErr)
			}
			old, err := os.ReadFile(filepath.Join(remote, "old-release"))
			if err != nil || string(old) != "preserve" {
				t.Fatalf("historical object changed: %q %v", old, err)
			}
			log, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "latest-retry" {
				if !strings.Contains(string(log), "s3 cp s3://bucket/latest.txt ") || readWorkflow(t, filepath.Join(remote, "latest.txt")) != tag+"\n" {
					t.Fatal("R2 retry must publish and read back the target pointer")
				}
				if output, err := checkNpmLatest(t, tag, tag); err != nil {
					t.Fatalf("npm retry after verified R2: %v: %s", err, output)
				}
			}
			if scenario == "identical" && strings.Contains(string(log), "put-object") {
				t.Fatal("matching immutable objects were rewritten")
			}
			if (scenario == "denied" || scenario == "prefixed-403") && strings.Contains(string(log), "put-object") {
				t.Fatal("read failure treated as absence")
			}
			if scenario == "conflict" || scenario == "race" {
				data, err := os.ReadFile(filepath.Join(remote, "caelis_0.79.1_darwin_amd64.tar.gz"))
				if err != nil {
					t.Fatal(err)
				}
				expected := "different"
				if scenario == "race" {
					expected = "competitor\n"
				}
				if string(data) != expected {
					t.Fatalf("existing object overwritten: %q", data)
				}
			}
		})
	}
}
