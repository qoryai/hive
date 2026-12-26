package kubernetes

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/qoryai/integrations/contracts"
)

// document is a valid settings document with the member name set to value, or without it
// when value is nil.
func document(t *testing.T, name string, value any) string {
	t.Helper()
	doc := map[string]any{
		"namespace": "example-runs", "image": testImage, "runtime_class": "example-class", "architecture": "amd64",
		"largest_machine": map[string]any{"vcpus": 1024, "memory_mib": 8388608, "disk_gib": 65536},
		"run_files":       "/etc/example",
	}
	if doc[name] = value; value == nil {
		delete(doc, name)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestParseSettings pins the settings of a valid document, with and without its optional
// members.
func TestParseSettings(t *testing.T) {
	s, err := ParseSettings([]byte(document(t, "image_pull_secret", "example.pull")))
	want := Settings{Namespace: "example-runs", Image: testImage, ImagePullSecret: "example.pull", RuntimeClass: "example-class",
		Largest: contracts.MachineSpec{VCPUs: 1024, MemoryMiB: 8388608, DiskGiB: 65536, Arch: "amd64"}, RunFiles: "/etc/example"}
	if err != nil || !reflect.DeepEqual(s, want) {
		t.Errorf("settings %+v, error %v, want %+v", s, err, want)
	}
	if s, err = ParseSettings([]byte(document(t, "kubeconfig", "/etc/example/kubeconfig"))); err != nil || s.Kubeconfig != "/etc/example/kubeconfig" || s.ImagePullSecret != "" {
		t.Errorf("settings %+v, error %v", s, err)
	}
}

// TestParseSettingsErrors pins each error, word for word. None quotes a value.
func TestParseSettingsErrors(t *testing.T) {
	const marker = "Marker7f3a"
	rule := func(name, text string) string { return "Set " + name + " in kubernetes.json to " + text + "." }
	namespace := rule("namespace", "a namespace's name: 1 to 63 lower-case letters, digits and hyphens")
	image := rule("image", "an image pinned by its digest, name@sha256: and 64 lower-case hexadecimal digits, of at most 327 characters")
	pull := rule("image_pull_secret", "the name of a Secret in namespace, or leave it out")
	class := rule("runtime_class", "the name of a RuntimeClass of the cluster, not of its handler")
	arch := rule("architecture", "amd64 or arm64")
	largest := rule("largest_machine", "an object with vcpus, 1 to 1024, memory_mib, 512 to 8388608, and disk_gib, 1 to 65536")
	files := rule("run_files", "the absolute path of the folder with the files that each run gets")
	config := rule("kubeconfig", "an absolute path, or leave it out when Hive runs in the cluster of the run pods")
	unknown := "Remove every member other than namespace, image, image_pull_secret, runtime_class, architecture, largest_machine, run_files and kubeconfig from kubernetes.json."
	size := func(change map[string]any) map[string]any {
		m := map[string]any{"vcpus": 1, "memory_mib": 512, "disk_gib": 1}
		maps.Copy(m, change)
		return m
	}
	for _, tc := range []struct{ doc, want string }{
		{"", "Write kubernetes.json as one JSON object: the file is empty."},
		{`["` + marker + `"]`, "Write kubernetes.json as one JSON object."},
		{`null`, "Write kubernetes.json as one JSON object."},
		{`{"namespace": "` + marker + `",}`, "Fix the JSON in kubernetes.json at byte offset 26."},
		{`{"namespace": "a", "namespace": "` + marker + `"}`, "Write each member once in kubernetes.json."},
		{`{}`, "Add the missing members to kubernetes.json: namespace, image, runtime_class, architecture, largest_machine, run_files."},
		{document(t, "runtime_class", nil), "Add the missing members to kubernetes.json: runtime_class."},
		{document(t, "sandbox", marker), unknown},
		{document(t, "namespace", marker), namespace},
		{document(t, "namespace", ""), namespace},
		{document(t, "namespace", "-a"), namespace},
		{document(t, "namespace", "a.b"), namespace},
		{document(t, "namespace", "a/../b"), namespace},
		{document(t, "namespace", strings.Repeat("a", 64)), namespace},
		{document(t, "namespace", 7), namespace},
		{document(t, "image", "registry.example.com/"+marker+":1"), image},
		{document(t, "image", strings.Repeat("a", 257)+testImage[len(testImage)-71:]), image},
		{document(t, "image_pull_secret", marker), pull},
		{document(t, "image_pull_secret", ""), pull},
		{document(t, "runtime_class", marker), class},
		{document(t, "runtime_class", ""), class},
		{document(t, "architecture", "x86_64"), arch},
		{document(t, "largest_machine", marker), largest},
		{document(t, "largest_machine", map[string]any{"vcpus": 1, "memory_mib": 512}), largest},
		{document(t, "largest_machine", size(map[string]any{marker: 1})), largest},
		{document(t, "largest_machine", size(map[string]any{"vcpus": 0})), largest},
		{document(t, "largest_machine", size(map[string]any{"vcpus": 1025})), largest},
		{document(t, "largest_machine", size(map[string]any{"vcpus": 1.5})), largest},
		{document(t, "largest_machine", size(map[string]any{"vcpus": "1"})), largest},
		{document(t, "largest_machine", size(map[string]any{"vcpus": nil})), largest},
		{strings.Replace(document(t, "run_files", "/a"), `"disk_gib"`, `"vcpus":1,"disk_gib"`, 1), "Write each member once in kubernetes.json."},
		{document(t, "largest_machine", size(map[string]any{"memory_mib": 511})), largest},
		{document(t, "largest_machine", size(map[string]any{"disk_gib": 65537})), largest},
		{document(t, "run_files", "etc/"+marker), files},
		{document(t, "run_files", "/etc/../"+marker), files},
		{document(t, "kubeconfig", marker), config},
		{document(t, "kubeconfig", ""), config},
	} {
		_, err := ParseSettings([]byte(tc.doc))
		if err == nil {
			t.Errorf("%s: no error", tc.doc)
			continue
		}
		if f := failureOf(t, err); f.Kind != contracts.FailureDefect || f.Message != tc.want {
			t.Errorf("%s: %s: %s\nwant %s", tc.doc, f.Kind, f.Message, tc.want)
		}
	}
}

// TestReadSettingsFile pins the errors of a missing, an unreadable and a large file.
func TestReadSettingsFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "kubernetes.json")
	locked := writeFile(t, "kubernetes.json", "{}")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want string }{
		{missing, "Create kubernetes.json at the path in the provisioner's adapter.settings: opening it failed: no such file or directory: " + missing},
		{locked, fmt.Sprintf("Make kubernetes.json readable by uid %d: opening it failed: permission denied: %s", os.Geteuid(), locked)},
		{t.TempDir(), "Fix kubernetes.json: reading it failed: "},
		{writeFile(t, "kubernetes.json", strings.Repeat(" ", 64<<10+1)), "Shorten kubernetes.json to at most 64 KiB."},
	} {
		if tc.path == locked && os.Geteuid() == 0 {
			continue
		}
		if _, err := ReadSettings(tc.path); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("error %v, want %s", err, tc.want)
		}
	}
}

// TestReadRunFiles pins the files of a mounted folder, whose files are links to a folder
// that starts with "..", and each refusal. No error contains a part of a file.
func TestReadRunFiles(t *testing.T) {
	folder := func(files map[string]string) string {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "..data"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, "..data", name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	got, err := readRunFiles(folder(map[string]string{"example.yaml": testFile, "b_2": strings.Repeat("x", maxRunFiles-len(testFile))}))
	if err != nil || len(got) != 2 || string(got["example.yaml"]) != testFile {
		t.Errorf("%d files, error %v", len(got), err)
	}
	nested := t.TempDir()
	if err := os.Mkdir(filepath.Join(nested, "example"), 0o700); err != nil {
		t.Fatal(err)
	}
	const only = "Keep only files in the folder run_files of kubernetes.json, with names of letters, digits, hyphens, dots and underscores."
	for _, tc := range []struct{ dir, want string }{
		{folder(map[string]string{"start-data": testFile}), "Remove the file start-data from the folder run_files of kubernetes.json: the adapter writes that file for each run."},
		{folder(map[string]string{"a b": testFile}), only},
		{nested, only},
		{folder(map[string]string{"a": testFile, "b": strings.Repeat("x", maxRunFiles-len(testFile)+1)}), "Shorten the files in the folder run_files of kubernetes.json to at most 1008 KiB together: a Secret of Kubernetes takes no more."},
		{filepath.Join(nested, "none"), fmt.Sprintf("Make the folder run_files of kubernetes.json and its files readable by uid %d: reading them failed: no such file or directory: ", os.Geteuid())},
	} {
		_, err := readRunFiles(tc.dir)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) || strings.Contains(err.Error(), testFile) {
			t.Errorf("error %v, want %s", err, tc.want)
		}
	}
}
