package kubernetes

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// Settings are the adapter's settings, from its settings file kubernetes.json.
type Settings struct {
	// Namespace is the namespace of the run pods.
	Namespace string
	// Image is the machine image of the run pods, pinned by its digest.
	Image string
	// ImagePullSecret is the name of the Secret in Namespace that pulls Image, or "".
	ImagePullSecret string
	// RuntimeClass is the name of the RuntimeClass of the run pods, which selects their
	// sandbox.
	RuntimeClass string
	// Largest is the largest machine that the adapter makes, its one offer. Its Arch is
	// the member architecture, and its Virtualization is false.
	Largest contracts.MachineSpec
	// RunFiles is the folder with the files that each run gets.
	RunFiles string
	// Kubeconfig is the path of the kubeconfig, or "" when the adapter runs in the
	// cluster of the run pods.
	Kubeconfig string
}

// The members of the settings file.
const (
	namespaceMember    = "namespace"
	imageMember        = "image"
	pullSecretMember   = "image_pull_secret"
	runtimeClassMember = "runtime_class"
	architectureMember = "architecture"
	largestMember      = "largest_machine"
	runFilesMember     = "run_files"
	kubeconfigMember   = "kubeconfig"
)

// required and optional are the members, in the order an error lists the missing ones
// and the settings check them.
var (
	required = []string{namespaceMember, imageMember, runtimeClassMember, architectureMember, largestMember, runFilesMember}
	optional = []string{pullSecretMember, kubeconfigMember}
)

// maxFile is the most bytes a settings file may contain.
const maxFile = 64 << 10

// settingsFile is how an error refers to the adapter's settings file.
const settingsFile = "kubernetes.json"

// The rule of each member, which the error of a wrong value states. An error never
// quotes a value.
var rules = map[string]string{
	namespaceMember:    "a namespace's name: 1 to 63 lower-case letters, digits and hyphens",
	imageMember:        "an image pinned by its digest, name@sha256: and 64 lower-case hexadecimal digits, of at most 327 characters",
	pullSecretMember:   "the name of a Secret in " + namespaceMember + ", or leave it out",
	runtimeClassMember: "the name of a RuntimeClass of the cluster, not of its handler",
	architectureMember: "amd64 or arm64",
	largestMember:      "an object with vcpus, 1 to 1024, memory_mib, 512 to 8388608, and disk_gib, 1 to 65536",
	runFilesMember:     "the absolute path of the folder with the files that each run gets",
	kubeconfigMember:   "an absolute path, or leave it out when Hive runs in the cluster of the run pods",
}

// msgUnknownMember is the error of a member that is neither required nor optional.
const msgUnknownMember = "Remove every member other than namespace, image, image_pull_secret, runtime_class, architecture, largest_machine, run_files and kubeconfig from " + settingsFile + "."

var (
	// labelShape is a name of Kubernetes with no dot, such as a namespace's.
	labelShape = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// nameShape is a name of Kubernetes, such as a Secret's, of at most 253 characters.
	nameShape = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	// digestShape and maxImage are the rule of prebuild_image in the provisioner's
	// settings.
	digestShape = regexp.MustCompile(`^.+@sha256:[0-9a-f]{64}$`)
	archShape   = regexp.MustCompile(`^(amd64|arm64)$`)
	// wholeNumber is a JSON number with no sign, fraction or exponent, of at most 9
	// digits.
	wholeNumber = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})$`)
)

// The most characters of an image and of a name of Kubernetes, and the most bytes of a
// path.
const (
	maxImage = 327
	maxName  = 253
	maxPath  = 4096
)

// ReadSettings reads the settings file at path, as [ParseSettings] reads its bytes. A
// file larger than 64 KiB is refused. Its errors are *adapterio.Failure of the kind
// defect.
func ReadSettings(path string) (Settings, error) {
	f, err := os.Open(path)
	if err != nil {
		return Settings{}, fileError(err, "opening")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return Settings{}, fileError(err, "reading")
	}
	if len(b) > maxFile {
		return Settings{}, defect("Shorten " + settingsFile + " to at most 64 KiB.")
	}
	return ParseSettings(b)
}

// fileError is the error of opening or reading the settings file, op, that failed with
// err. The file's path comes last, so the cut of a long message removes the end of the
// path, not the cause.
func fileError(err error, op string) error {
	cause, path := pathCause(err)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return defect(fmt.Sprintf("Create %s at the path in the provisioner's adapter.settings: %s it failed: %v%s", settingsFile, op, cause, path))
	case errors.Is(err, fs.ErrPermission):
		return defect(fmt.Sprintf("Make %s readable by uid %d: %s it failed: %v%s", settingsFile, os.Geteuid(), op, cause, path))
	}
	return defect(fmt.Sprintf("Fix %s: %s it failed: %v%s", settingsFile, op, cause, path))
}

// pathCause splits a *fs.PathError into its cause and ": " with its path. The path of
// any other error is "".
func pathCause(err error) (cause error, path string) {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err, ": " + pathErr.Path
	}
	return err, ""
}

// ParseSettings reads the settings document b: one JSON object, each member once,
// every member known, every required member present, each value of its type and
// within its bounds. An error starts with the fix, names the settings file, and
// quotes no value and no member name of b. Its errors are *adapterio.Failure of the
// kind defect.
func ParseSettings(b []byte) (Settings, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return Settings{}, defect("Write " + settingsFile + " as one JSON object: the file is empty.")
	}
	var doc map[string]jsontext.Value
	err := jsonv2.Unmarshal(b, &doc)
	var syntax *jsontext.SyntacticError
	switch {
	case errors.Is(err, jsontext.ErrDuplicateName):
		return Settings{}, defect("Write each member once in " + settingsFile + ".")
	case errors.As(err, &syntax):
		return Settings{}, defect(fmt.Sprintf("Fix the JSON in %s at byte offset %d.", settingsFile, syntax.ByteOffset))
	case err != nil || doc == nil:
		return Settings{}, defect("Write " + settingsFile + " as one JSON object.")
	}
	for name := range doc {
		if !slices.Contains(required, name) && !slices.Contains(optional, name) {
			return Settings{}, defect(msgUnknownMember)
		}
	}
	var missing []string
	for _, name := range required {
		if _, ok := doc[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return Settings{}, defect(fmt.Sprintf("Add the missing members to %s: %s.", settingsFile, strings.Join(missing, ", ")))
	}
	var s Settings
	var arch string
	for _, name := range slices.Concat(required, optional) {
		raw, ok := doc[name]
		if !ok {
			continue
		}
		var good bool
		switch name {
		case namespaceMember:
			s.Namespace, good = matching(raw, labelShape, maxName)
		case imageMember:
			s.Image, good = matching(raw, digestShape, maxImage)
		case pullSecretMember:
			s.ImagePullSecret, good = matching(raw, nameShape, maxName)
		case runtimeClassMember:
			s.RuntimeClass, good = matching(raw, nameShape, maxName)
		case architectureMember:
			arch, good = matching(raw, archShape, maxName)
		case largestMember:
			s.Largest, good = largest(raw)
		case runFilesMember:
			s.RunFiles, good = absolute(raw)
		case kubeconfigMember:
			s.Kubeconfig, good = absolute(raw)
		}
		if !good {
			return Settings{}, defect(fmt.Sprintf("Set %s in %s to %s.", name, settingsFile, rules[name]))
		}
	}
	s.Largest.Arch = arch
	return s, nil
}

// text is a JSON string.
func text(raw jsontext.Value) (string, bool) {
	var s string
	if raw.Kind() != '"' || jsonv2.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// matching is a string of at most limit characters that shape matches.
func matching(raw jsontext.Value, shape *regexp.Regexp, limit int) (string, bool) {
	s, ok := text(raw)
	return s, ok && utf8.RuneCountInString(s) <= limit && shape.MatchString(s)
}

// absolute is an absolute path with no . or .. element, double slash, trailing slash or
// NUL byte.
func absolute(raw jsontext.Value) (string, bool) {
	s, ok := text(raw)
	return s, ok && filepath.IsAbs(s) && filepath.Clean(s) == s && len(s) <= maxPath && !strings.ContainsRune(s, 0)
}

// largest reads the member largest_machine: an object with exactly its three members,
// each within the bounds of a machine spec in the provisioner contract.
func largest(raw jsontext.Value) (contracts.MachineSpec, bool) {
	var m map[string]jsontext.Value
	if raw.Kind() != '{' || jsonv2.Unmarshal(raw, &m) != nil || len(m) != 3 {
		return contracts.MachineSpec{}, false
	}
	var spec contracts.MachineSpec
	for _, b := range []struct {
		name      string
		low, high int
		field     *int
	}{
		{"vcpus", 1, 1024, &spec.VCPUs},
		{"memory_mib", 512, 8388608, &spec.MemoryMiB},
		{"disk_gib", 1, 65536, &spec.DiskGiB},
	} {
		v := m[b.name]
		if v.Kind() != '0' || !wholeNumber.Match(v) {
			return contracts.MachineSpec{}, false
		}
		n, err := strconv.Atoi(string(v))
		if err != nil || n < b.low || n > b.high {
			return contracts.MachineSpec{}, false
		}
		*b.field = n
	}
	return spec, true
}

// defect returns a failure of the kind defect with message.
func defect(message string) error {
	return &adapterio.Failure{Kind: contracts.FailureDefect, Message: message}
}
