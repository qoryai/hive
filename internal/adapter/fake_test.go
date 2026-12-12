package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// fakeSwitch makes the test binary act as a fake machine adapter. Its name does not
// start with QORY_, so the runner passes it to the adapter.
const fakeSwitch = "MACHINE_ADAPTER_TEST_FAKE"

func TestMain(m *testing.M) {
	if os.Getenv(fakeSwitch) == "1" {
		os.Exit(fake(os.Args[1:]))
	}
	if err := os.Setenv(fakeSwitch, "1"); err != nil {
		panic(err)
	}
	// Under -race, a process that exits with status 0 waits 1 s by default.
	if err := os.Setenv("GORACE", "atexit_sleep_ms=0"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// config is the fake adapter's settings file.
type config struct {
	// Mode is serve, stderr, fail, raw, flood, biglog, hang, sleep, daemon, orphan or
	// signal. Mode stderr serves as serve does, after it writes [stderrLines] of the
	// start data to standard error.
	// Mode daemon leaves a child that holds standard output; mode orphan leaves a
	// child that does not. Both write Stdout and exit with status 0.
	Mode string `json:"mode"`
	// Report is the file to which the fake writes what it received.
	Report string `json:"report,omitempty"`
	// StartDataSHA256 is the hex SHA-256 of the start data that the fake expects in a
	// make request, so the settings file never contains the start data.
	StartDataSHA256 string `json:"start_data_sha256,omitempty"`
	// Kind and Message are the failure of mode fail. The Message echo writes the start
	// data, and echo64 writes it as base64.
	Kind    string `json:"kind,omitempty"`
	Message string `json:"message,omitempty"`
	// Stdout and Status are the output and the exit status of mode raw.
	Stdout string `json:"stdout,omitempty"`
	Status int    `json:"status,omitempty"`
	// PIDFile is where mode sleep writes its process id.
	PIDFile string `json:"pid_file,omitempty"`
	// GroupFile is where modes hang, daemon and orphan write their process id, which
	// is the id of the process group.
	GroupFile string `json:"group_file,omitempty"`
}

// bigLog is a log answer whose line, with its line feed, is 1 MiB or at most 5 bytes
// less: control characters, each escaped as 6 bytes.
func bigLog() contracts.MachinesLogAnswer {
	return adapterio.LogAnswer(strings.Repeat("\x01", adapterio.MaxLog), false)
}

// writePID writes the process id to path through a rename, so a reader finds either
// no file or the whole id.
func writePID(path string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// report is what the fake received.
type report struct {
	Args           []string `json:"args"`
	QoryEnv        []string `json:"qory_env"`
	KeptEnv        bool     `json:"kept_env"`
	StartDataMatch bool     `json:"start_data_match"`
}

// fake runs as the adapter: args are <command> --settings FILE.
func fake(args []string) int {
	if len(args) != 3 {
		return 9
	}
	b, err := os.ReadFile(args[2])
	if err != nil {
		return 9
	}
	var cfg config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return 9
	}
	switch cfg.Mode {
	case "sleep":
		_ = writePID(cfg.PIDFile)
		time.Sleep(10 * time.Minute)
		return 0
	case "hang", "daemon", "orphan":
		if err := writePID(cfg.GroupFile); err != nil {
			return 9
		}
		child := config{Mode: "sleep", PIDFile: cfg.PIDFile}
		cb, _ := json.Marshal(child)
		path := args[2] + ".child"
		if err := os.WriteFile(path, cb, 0o600); err != nil {
			return 9
		}
		cmd := exec.Command(os.Args[0], "sleep", "--settings", path)
		if cfg.Mode == "daemon" {
			cmd.Stdout = os.Stdout
		}
		if err := cmd.Start(); err != nil {
			return 9
		}
		for range 200 {
			if _, err := os.Stat(cfg.PIDFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if cfg.Mode == "daemon" || cfg.Mode == "orphan" {
			_, _ = io.ReadAll(os.Stdin)
			_, _ = os.Stdout.WriteString(cfg.Stdout)
			return 0
		}
		time.Sleep(10 * time.Minute)
		return 0
	case "signal":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Minute)
		return 0
	case "flood":
		chunk := bytes.Repeat([]byte("a"), 64*1024)
		for {
			if _, err := os.Stdout.Write(chunk); err != nil {
				return 0
			}
		}
	case "biglog":
		_, _ = io.ReadAll(os.Stdin)
		doc, _ := adapterio.Encode(bigLog())
		_, _ = os.Stdout.Write(append(doc, '\n'))
		return 0
	case "raw":
		_, _ = io.ReadAll(os.Stdin)
		_, _ = os.Stdout.WriteString(cfg.Stdout)
		return cfg.Status
	}

	stdin, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 9
	}
	rep := report{Args: args}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "QORY_") {
			rep.QoryEnv = append(rep.QoryEnv, strings.SplitN(kv, "=", 2)[0])
		}
		if kv == "ADAPTER_TEST_KEEP=1" {
			rep.KeptEnv = true
		}
	}
	if _, data, err := adapterio.DecodeMake(stdin); err == nil {
		sum := sha256.Sum256(data)
		rep.StartDataMatch = hex.EncodeToString(sum[:]) == cfg.StartDataSHA256
	}
	if cfg.Report != "" {
		rb, _ := json.Marshal(rep)
		if err := os.WriteFile(cfg.Report, rb, 0o600); err != nil {
			return 9
		}
	}
	fmt.Fprintf(os.Stderr, "fake adapter: %s ran\n", args[0])
	if _, data, err := adapterio.DecodeMake(stdin); err == nil && cfg.Mode == "stderr" {
		_, _ = os.Stderr.WriteString(stderrLines(data))
	}
	return adapterio.Serve(context.Background(), args, bytes.NewReader(stdin), os.Stdout, &handler{cfg: cfg})
}

// stderrLines is what mode stderr writes to standard error for the start data data:
// a plain line, the run code, a window of the start data in base64, a line longer
// than the bound with the run code after the bound, and a last line with no line feed.
func stderrLines(data []byte) string {
	var doc struct {
		RunCode string `json:"run_code"`
	}
	_ = json.Unmarshal(data, &doc)
	window := base64.StdEncoding.EncodeToString(data)[20 : 20+adapterio.StartDataWindow]
	return "plain line\n" +
		"redeem " + strings.TrimPrefix(doc.RunCode, "qecr_") + "\n" +
		"window " + window + " end\n" +
		strings.Repeat("c", maxStderrLine+10) + doc.RunCode + "\n" +
		"last line"
}

// handler is the fake adapter's [adapterio.Handler].
type handler struct{ cfg config }

func (h *handler) err(req []byte) error {
	if h.cfg.Mode != "fail" {
		return nil
	}
	msg := h.cfg.Message
	switch msg {
	case "echo":
		msg = "Check the start data " + string(req)
	case "echo64":
		msg = "Check the start data " + base64.StdEncoding.EncodeToString(req)
	}
	return &adapterio.Failure{Kind: h.cfg.Kind, Message: msg}
}

// fakeOffer is the one machine that the fake adapter makes.
var fakeOffer = contracts.MachineSpec{VCPUs: 2, MemoryMiB: 4096, DiskGiB: 100, Arch: "amd64"}

func (h *handler) Check(context.Context, string, contracts.MachinesCheck) (contracts.MachinesCheckAnswer, error) {
	return contracts.MachinesCheckAnswer{Offers: []contracts.MachineSpec{fakeOffer}}, h.err(nil)
}

// machines reads the fake's machines, by dispatch id, from the file beside its report.
func (h *handler) machines() map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(h.cfg.Report + ".machines"); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// Make makes at most one machine per dispatch id, of the one machine fakeOffer, the
// type example-type, for a machine spec that fakeOffer fits.
func (h *handler) Make(_ context.Context, _ string, req contracts.MachinesMake, startData []byte) (contracts.MachinesMakeAnswer, error) {
	if err := h.err(startData); err != nil {
		return contracts.MachinesMakeAnswer{}, err
	}
	if !fakeOffer.Fits(req.MachineSpec) {
		return contracts.MachinesMakeAnswer{}, &adapterio.Failure{Kind: contracts.FailureDefect, Message: "Add a machine that fits the machine spec to the adapter's settings: none fits"}
	}
	m := h.machines()
	if id, ok := m[req.DispatchID]; ok {
		return contracts.MachinesMakeAnswer{ID: id, MachineType: "example-type"}, nil
	}
	id := fmt.Sprintf("i-%017x", len(m)+1)
	m[req.DispatchID] = id
	b, _ := json.Marshal(m)
	if err := os.WriteFile(h.cfg.Report+".machines", b, 0o600); err != nil {
		return contracts.MachinesMakeAnswer{}, err
	}
	return contracts.MachinesMakeAnswer{ID: id, MachineType: "example-type"}, nil
}

func (h *handler) List(_ context.Context, _ string, req contracts.MachinesList) (contracts.MachinesListAnswer, error) {
	m := contracts.Machine{ID: "i-0123456789abcdef0", DispatchID: testDispatchID, State: contracts.MachineRunning, Started: "2026-10-22T10:00:00Z"}
	return contracts.MachinesListAnswer{Machines: []contracts.Machine{m}}, h.err(nil)
}

func (h *handler) Log(context.Context, string, contracts.MachinesLog) (contracts.MachinesLogAnswer, error) {
	return contracts.MachinesLogAnswer{Log: "boot\n"}, h.err(nil)
}

// Delete returns deleting for a machine that the fake made, and gone for any other id.
func (h *handler) Delete(_ context.Context, _ string, req contracts.MachinesDelete) (contracts.MachinesDeleteAnswer, error) {
	if err := h.err(nil); err != nil {
		return contracts.MachinesDeleteAnswer{}, err
	}
	for _, id := range h.machines() {
		if id == req.ID {
			return contracts.MachinesDeleteAnswer{State: contracts.MachineDeleting}, nil
		}
	}
	return contracts.MachinesDeleteAnswer{State: contracts.MachineGone}, nil
}
