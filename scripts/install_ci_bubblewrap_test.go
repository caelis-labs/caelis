package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestInstallCIBubblewrapMirrorFallback(t *testing.T) {
	t.Parallel()
	const stub = `
set -eu
sudo() { "$@"; }
timeout() {
  case "$1" in
    8) return 0 ;;
    --kill-after=5s) shift 2; "$@" ;;
    *) return 2 ;;
  esac
}
apt-get() {
  local source='' isolated='' strict='' mirror pocket expected actual=0 arg
  for arg; do
    case "$arg" in
      Dir::Etc::sourcelist=*) source="${arg#*=}" ;;
      Dir::Etc::sourceparts=-) isolated=yes ;;
      APT::Update::Error-Mode=any) strict=yes ;;
    esac
  done
  [[ -f "$source" && "$isolated" == yes ]] || return 2
  for mirror in https://mirror.its.umich.edu/ubuntu https://archive.ubuntu.com/ubuntu; do
    expected=$(for pocket in jammy jammy-updates jammy-security; do
      printf 'deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] %s %s main universe\n' "$mirror" "$pocket"
    done)
    if [[ $(<"$source") == "$expected" ]]; then
      actual=1
      break
    fi
  done
  [[ "$actual" == 1 ]] || return 2
  printf 'apt %s %s\n' "$1" "$mirror"
  case "$1" in
    update) [[ "$strict" == yes && "${UPDATE_OK:-}" == "$mirror" ]] ;;
    install) [[ "$2 $3" == '-y bubblewrap' && "${UPDATE_OK:-}" == "$mirror" && "${INSTALL_FAIL:-}" != yes ]] ;;
    *) return 2 ;;
  esac
}
export -f sudo timeout apt-get
exec "$BASH" ./install_ci_bubblewrap.sh
`
	const preferred = "https://mirror.its.umich.edu/ubuntu"
	const official = "https://archive.ubuntu.com/ubuntu"
	for _, tc := range []struct {
		name     string
		updateOK string
		fail     bool
		want     string
	}{
		{name: "preferred", updateOK: preferred, want: "apt update " + preferred + "\napt install " + preferred},
		{name: "fallback", updateOK: official, want: "apt update " + preferred + "\napt update " + official + "\napt install " + official},
		{name: "all updates fail", fail: true, want: "apt update " + preferred + "\napt update " + official},
		{name: "install fails", updateOK: preferred, fail: true, want: "apt update " + preferred + "\napt install " + preferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(testBash(t), "-c", stub)
			cmd.Env = append(cmd.Environ(), "UPDATE_OK="+tc.updateOK, "INSTALL_FAIL=")
			if tc.fail && tc.updateOK != "" {
				cmd.Env = append(cmd.Env, "INSTALL_FAIL=yes")
			}
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.fail {
				t.Fatalf("installer exit = %v\n%s", err, out)
			}
			var calls []string
			for line := range strings.SplitSeq(string(out), "\n") {
				if strings.HasPrefix(line, "apt ") {
					calls = append(calls, line)
				}
			}
			if got := strings.Join(calls, "\n"); got != tc.want {
				t.Fatalf("apt calls = %q, want %q\n%s", got, tc.want, out)
			}
		})
	}
}
