package kubernetes

import (
	"encoding/json"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/qoryai/hive/internal/adapterio"
)

// python runs wall.py as a module, without its main program, then script, and returns
// standard output. The script finds the module's names as its names, and args as
// sys.argv[2:].
func python(t *testing.T, script string, args ...string) string {
	t.Helper()
	path, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("install python3 to run this test: %v", err)
	}
	const load = "import sys\n__name__ = 'wall'\nexec(compile(sys.argv[1], 'wall.py', 'exec'))\n"
	cmd := exec.Command(path, append([]string{"-I", "-c", load + script, wall}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python3: %v\n%s", err, &stderr)
	}
	return string(out)
}

// TestWallArgument pins that Kubernetes passes wall.py unchanged: it expands a $ in an
// argument.
func TestWallArgument(t *testing.T) {
	if wall == "" || strings.Contains(wall, "$") {
		t.Error("wall.py is empty or contains a $")
	}
}

// The lines of a failed network test.
const (
	wallOpen   = "Use a network plugin that blocks run pods as the README describes. The run did not start, because this pod still reached: "
	wallUnsent = "Let root in run pods open connections and send pings. The run did not start, because these tests could not be sent: "
	wallNoGate = "Check that the gateway runs at 192.0.2.10:8443 and that the NetworkPolicy allows it. The run did not start, because the gateway did not answer for 2 minutes."
)

// TestWallDecision pins the decision on a round for each target: a round passes only when
// the gateway answers and every other target was tried and did not.
func TestWallDecision(t *testing.T) {
	const script = `
rounds = json.loads(sys.argv[2])
print(json.dumps([decide(r, sys.argv[3]) for r in rounds]))
`
	targets := []string{"Kubernetes API", "cloud metadata", "node port 10250", "node ping", "IPv6 ping"}
	type round map[string]string
	closed := func(change ...string) round {
		r := round{"gateway": "open"}
		for _, name := range targets {
			r[name] = "closed"
		}
		for i := 0; i < len(change); i += 2 {
			r[change[i]] = change[i+1]
		}
		return r
	}
	rounds, want := []round{closed()}, []string{""}
	add := func(line string, change ...string) {
		rounds, want = append(rounds, closed(change...)), append(want, line)
	}
	for _, name := range targets {
		add(wallOpen+name+".", name, "open")
		add(wallOpen+name+".", name, "open", "gateway", "closed")
		add(wallUnsent+name+".", name, "unsent")
	}
	add(wallNoGate, "gateway", "closed")
	add(wallNoGate, "gateway", "unsent")
	add(wallOpen+"node ping.", "node ping", "open", "IPv6 ping", "unsent")
	// JSON sorts the names of a round here.
	add(wallOpen+"IPv6 ping, Kubernetes API, node ping, node port 10250.", "Kubernetes API", "open", "node port 10250", "open", "node ping", "open", "IPv6 ping", "open")

	arg, err := json.Marshal(rounds)
	if err != nil {
		t.Fatal(err)
	}
	var got []*string
	if err := json.Unmarshal([]byte(python(t, script, string(arg), "192.0.2.10:8443")), &got); err != nil || len(got) != len(want) {
		t.Fatalf("%d lines, error %v", len(got), err)
	}
	for i, line := range got {
		if (line == nil) != (want[i] == "") || line != nil && *line != want[i] {
			t.Errorf("%v: line %v, want %q", rounds[i], line, want[i])
		}
	}
	all := strings.Join(targets, ", ")
	for _, line := range []string{wallOpen + all + ".", wallUnsent + all + ".", strings.Replace(wallNoGate, "192.0.2.10:8443", "[2001:db8:1111:2222:3333:4444:5555:6666]:8443", 1)} {
		if n := utf8.RuneCountInString(line); n > adapterio.MaxMessage {
			t.Errorf("%d characters: %s", n, line)
		}
	}
}

// TestWallRounds pins that the test goes on until a round in which the gateway answers and
// nothing else does, that it ends after 2 minutes, and that a try that fails in any way
// counts as not sent. The clock and the targets are false.
func TestWallRounds(t *testing.T) {
	const script = `
START_DATA = sys.argv[2]
clock = [0]
time.monotonic = lambda: clock[0]
def sleep(seconds): clock[0] += seconds + TRY_SECONDS
time.sleep = sleep
def script(name, plan):
    left = list(plan)
    def target():
        did = left.pop(0) if len(left) > 1 else left[0]
        if did == "raise": raise RuntimeError(open(START_DATA).read())
        return did
    return target
plan = json.loads(sys.argv[3])
def tries(address, port): return {name: script(name, p) for name, p in plan.items()}
print(json.dumps([main(), clock[0]]))
`
	data := writeFile(t, "start-data", string(testData))
	for _, tc := range []struct {
		plan, want string
		least      int
	}{
		{`{"gateway": ["open"], "node ping": ["closed"]}`, "", 0},
		// Two rounds that each show only half do not make one that passes.
		{`{"gateway": ["open", "closed"], "node ping": ["open", "closed"]}`, wallNoGate, 120},
		{`{"gateway": ["closed", "closed", "open"], "node ping": ["open", "closed"]}`, "", 8},
		{`{"gateway": ["open"], "node ping": ["raise"]}`, wallUnsent + "node ping.", 120},
		{`{"gateway": ["open"], "node ping": ["open"]}`, wallOpen + "node ping.", 120},
	} {
		out := python(t, script, data, tc.plan)
		wantNoSecret(t, out)
		var got [2]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		line, _ := got[0].(string)
		if took := int(got[1].(float64)); line != tc.want || took < tc.least || took > tc.least+4 {
			t.Errorf("%s: line %q after %d s, want %q after %d s", tc.plan, line, took, tc.want, tc.least)
		}
	}
}

// TestWallGateway pins the gateway's address and port from the start data, and that bad
// start data gives one line with no part of it.
func TestWallGateway(t *testing.T) {
	const script = `
START_DATA = sys.argv[2]
def tries(address, port):
    print(address, port)
    return {"gateway": lambda: OPEN}
print(main())
`
	for data, want := range map[string]string{
		string(testData): "192.0.2.10 8443\nNone\n",
		`{"gateway": {"url": "https://gateway.example.com", "address": "2001:db8::1"}}`: "2001:db8::1 443\nNone\n",
		`{"run_code": "example-7f3a"`:                            badStartData,
		`{"gateway": {"url": "https://a:b", "address": "::1"}}`:  badStartData,
		`{"gateway": {"url": "https://a", "address": "a.test"}}`: badStartData,
	} {
		if got := python(t, script, writeFile(t, "start-data", data)); got != want {
			t.Errorf("%s: output %q, want %q", data, got, want)
		}
	}
}

const badStartData = "Report this defect in Hive: the start data has no gateway with an address and a URL.\n"

// TestWallConnect pins that an accepted connection is open, a refused one is closed, and
// one that could not be sent is neither.
func TestWallConnect(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone.Close()
	port := func(l net.Listener) string { return strconv.Itoa(l.Addr().(*net.TCPAddr).Port) }
	const script = `
print(attempt(lambda: connect("127.0.0.1", int(sys.argv[2]))), attempt(lambda: connect("127.0.0.1", int(sys.argv[3]))))
class Socket:
    def __init__(self, *args): pass
    def __enter__(self): return self
    def __exit__(self, *args): pass
    def settimeout(self, seconds): pass
    def connect(self, address): raise self.error
socket.socket = Socket
for error in [TimeoutError(), OSError(errno.EHOSTUNREACH, ""), OSError(errno.ENETUNREACH, ""), PermissionError(errno.EPERM, "")]:
    Socket.error = error
    print(attempt(lambda: connect("192.0.2.1", 1)))
print(attempt(lambda: connect("", 10250)))
`
	if got, want := python(t, script, port(l), port(gone)), "open closed\nclosed\nclosed\nclosed\nunsent\nunsent\n"; got != want {
		t.Errorf("output %q, want %q", got, want)
	}
}

// TestWallPing pins the echo request, the reply that counts, and what a ping does with
// false sockets: a reply is open, silence and the pod's reply to itself are closed, and a
// request that cannot be sent is neither.
func TestWallPing(t *testing.T) {
	const script = `
text = bytes(range(16))
v4, v6 = request(False, 0x1234, text), request(True, 0x1234, text)
total = sum(struct.unpack("!%dH" % (len(v4) // 2), v4))
while total >> 16: total = (total & 0xffff) + (total >> 16)
print(v4[:2].hex(), hex(total), v6[:4].hex(), v4[4:] == v6[4:] == b"\x12\x34\x00\x01" + text)
header = b"\x46" + bytes(23)
print(replies(False, 0x1234, text, header + b"\x00\x00\xff\xff" + v4[4:]), replies(True, 0x1234, text, b"\x81\x00\xff\xff" + v6[4:]))
print(replies(False, 0x1234, text, header + v4), replies(False, 0x1235, text, header + b"\x00\x00\xff\xff" + v4[4:]), replies(False, 1, text, b""), replies(True, 0x1234, bytes(16), b"\x81\x00\xff\xff" + v6[4:]))

clock = [0.0]
time.monotonic = lambda: clock[0]
class Socket:
    source = None
    def __init__(self, *args): self.sent = []
    def __enter__(self): return self
    def __exit__(self, *args): pass
    def sendto(self, packet, target):
        if Socket.error: raise Socket.error
        self.sent.append(packet)
        targets.append(target)
    def recvfrom(self, size):
        packet = self.sent.pop()
        clock[0] += 0.1
        return (b"\x81\x00" if v6 else header + b"\x00\x00") + packet[2:], (Socket.source, 0)
def ready(r, w, x, seconds):
    if Socket.source and r[0].sent: return [r, [], []]
    clock[0] += seconds
    return [[], [], []]
socket.socket, select.select = Socket, ready
lines = ["fe800000000000000000000000000001 02 40 20 80     eth0", "20010db8000000000000000000000001 0a 40 00 80     eth1", "00000000000000000000000000000001 01 80 10 80       lo"]
for v6, run in [(False, lambda: ping_node("192.0.2.1")), (True, lambda: ping_node("2001:db8::9")), (True, lambda: ping_neighbours(lines))]:
    for source, error in [("fe80::9%eth0", None), ("fe80::1%eth0", None), (None, None), (None, PermissionError(errno.EPERM, ""))]:
        targets, Socket.source, Socket.error = [], source, error
        print(attempt(run), end=" ")
    print()
targets, Socket.source, Socket.error = [], None, None
ping_neighbours(lines)
print(targets[:2], len(targets))
print(attempt(lambda: ping_neighbours(lines[2:])), attempt(lambda: ping_neighbours(["broken"])))
ADDRESSES = "/none"
print(attempt(neighbours))
`
	want := `0800 0xffff 80000000 True
True True
False False False False
open open closed unsent 
open open closed unsent 
open closed closed unsent 
[('ff02::1', 0, 0, 2), ('ff02::1', 0, 0, 10)] 6
closed unsent
closed
`
	if got := python(t, script); got != want {
		t.Errorf("output\n%s\nwant\n%s", got, want)
	}
}
