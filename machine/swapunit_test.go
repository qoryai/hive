package machine_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// swapCommands are the commands that qory-machine-swap runs. Each changes the computer,
// so the swap tests run the script with a stub of each and nothing else on PATH.
var swapCommands = []string{"chmod", "dd", "fallocate", "mkswap", "rm", "swapon"}

// swapStub is the script behind every swap stub. It appends its name and arguments to
// $STUB_LOG and writes no file. swapon --show prints $STUB_SWAPS. Each other swapon call
// adds 1 to the number in $STUB_SWAPON_CALLS, and fails while that number is at most
// $STUB_SWAPON_FAILS. With $STUB_FAIL_FALLOCATE or $STUB_FAIL_DD set, that stub fails.
const swapStub = `
name=${0##*/}
printf -v args ' %s' "$@"
printf '%s\n' "$name$args" >>"$STUB_LOG"
case $name in
swapon)
	if [[ $1 == --show ]]; then
		printf '%s' "${STUB_SWAPS:-}"
		exit 0
	fi
	calls=$(($(<"$STUB_SWAPON_CALLS") + 1))
	printf '%s' "$calls" >"$STUB_SWAPON_CALLS"
	((calls > ${STUB_SWAPON_FAILS:-0})) || exit 255
	;;
fallocate)
	[[ -z ${STUB_FAIL_FALLOCATE:-} ]] || exit 1
	;;
dd)
	[[ -z ${STUB_FAIL_DD:-} ]] || exit 1
	;;
chmod | mkswap | rm) ;;
*)
	exit 99
	;;
esac
`

// swapStubs makes the folder of the swap stubs and returns it. It stops the test if a
// command of the script resolves outside that folder.
func swapStubs(t *testing.T, sh string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range swapCommands {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!"+sh+"\n"+swapStub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range swapCommands {
		if got, want := resolve(dir, name), filepath.Join(dir, name); got != want {
			t.Fatalf("not running the script: %s resolves to %q, not to the stub %s", name, got, want)
		}
	}
	return dir
}

// TestSwapUnitTurnsOnSwap runs qory-machine-swap once per case, with the stubs as the
// only folder on PATH and the swap file under a temporary root folder. It checks the
// commands in the order they ran, stdout, stderr, and exit status 0.
func TestSwapUnitTurnsOnSwap(t *testing.T) {
	sh := bash(t)
	stubs := swapStubs(t, sh)
	for _, c := range []struct {
		name           string
		vars           []string
		log            []string
		stdout, stderr string
	}{
		{
			name: "swap is on",
			vars: []string{"STUB_SWAPS=/dev/sda2 partition 2G 0B -2"},
			log:  []string{"swapon --show --noheadings"},
		},
		{
			name: "fallocate works",
			log: []string{
				"swapon --show --noheadings", "rm -f F", "fallocate -l 4G F",
				"chmod 0600 F", "mkswap F", "swapon F",
			},
			stdout: "qory-machine-swap: 4 GiB of swap at F\n",
		},
		{
			name: "fallocate fails and dd works",
			vars: []string{"STUB_FAIL_FALLOCATE=1"},
			log: []string{
				"swapon --show --noheadings", "rm -f F", "fallocate -l 4G F",
				"rm -f F", "dd if=/dev/zero of=F bs=1M count=4096 status=none",
				"chmod 0600 F", "mkswap F", "swapon F",
			},
			stdout: "qory-machine-swap: 4 GiB of swap at F\n",
		},
		{
			name: "swapon refuses the file of fallocate and dd works",
			vars: []string{"STUB_SWAPON_FAILS=1"},
			log: []string{
				"swapon --show --noheadings", "rm -f F", "fallocate -l 4G F",
				"chmod 0600 F", "mkswap F", "swapon F",
				"rm -f F", "dd if=/dev/zero of=F bs=1M count=4096 status=none",
				"chmod 0600 F", "mkswap F", "swapon F",
			},
			stdout: "qory-machine-swap: 4 GiB of swap at F\n",
		},
		{
			name: "fallocate and dd fail",
			vars: []string{"STUB_FAIL_FALLOCATE=1", "STUB_FAIL_DD=1"},
			log: []string{
				"swapon --show --noheadings", "rm -f F", "fallocate -l 4G F",
				"rm -f F", "dd if=/dev/zero of=F bs=1M count=4096 status=none", "rm -f F",
			},
			stderr: "qory-machine-swap: no swap, making F failed.\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			log, calls := filepath.Join(dir, "log"), filepath.Join(dir, "swapon-calls")
			if err := os.WriteFile(calls, []byte("0"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(sh, "qory-machine-swap")
			cmd.Env = append([]string{
				"PATH=" + stubs,
				"QORY_MACHINE_ROOT=" + root,
				"STUB_LOG=" + log,
				"STUB_SWAPON_CALLS=" + calls,
			}, c.vars...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("the script failed: %v\nstderr: %s", err, stderr.String())
			}
			file := root + "/swapfile"
			b, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, line := range c.log {
				want = append(want, strings.ReplaceAll(line, "F", file))
			}
			if got := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"); !slices.Equal(got, want) {
				t.Errorf("the commands are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if got, want := stdout.String(), strings.ReplaceAll(c.stdout, "F", file); got != want {
				t.Errorf("stdout is %q, want %q", got, want)
			}
			if got, want := stderr.String(), strings.ReplaceAll(c.stderr, "F", file); got != want {
				t.Errorf("stderr is %q, want %q", got, want)
			}
			if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a path exists at %s after the script exits: %v", file, err)
			}
		})
	}
}

// TestSwapUnitFiles checks the swap unit file and the start of its script. The unit has
// no After=, because the units that it follows depend on the machine image, and no
// FailureAction= or Requires=, so a machine starts without swap when the unit fails.
func TestSwapUnitFiles(t *testing.T) {
	unit := read(t, "qory-machine-swap.service")
	unitSections := sections(unit)
	for section, lines := range map[string][]string{
		"[Unit]": {
			"Description=Turn on a 4 GiB swap file",
			"Before=qory-machine.service",
		},
		"[Service]": {
			"Type=oneshot",
			"ExecStart=/usr/local/libexec/qory/qory-machine-swap",
			"StandardOutput=journal+console",
			"StandardError=journal+console",
			"TimeoutStartSec=300",
		},
		"[Install]": {"WantedBy=multi-user.target"},
	} {
		for _, line := range lines {
			if !slices.Contains(unitSections[section], line) {
				t.Errorf("qory-machine-swap.service has no line %s in %s", line, section)
			}
		}
	}
	for _, line := range strings.Split(unit, "\n") {
		for _, key := range []string{"After=", "FailureAction=", "SuccessAction=", "Requires=", "RequiredBy="} {
			if strings.HasPrefix(line, key) {
				t.Errorf("qory-machine-swap.service has the line %s", line)
			}
		}
	}

	script := read(t, "qory-machine-swap")
	if !strings.HasPrefix(script, "#!/bin/bash\n") || !strings.Contains(script, "\nset -uo pipefail\n") {
		t.Errorf("qory-machine-swap does not start with #!/bin/bash and set -uo pipefail")
	}
	if got := mode(t, "qory-machine-swap"); got&0o111 == 0 {
		t.Errorf("qory-machine-swap has mode %v, want an executable", got)
	}
}
