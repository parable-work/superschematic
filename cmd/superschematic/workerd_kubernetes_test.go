package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	ir "github.com/parable-work/superschematic/ir"
)

// workerdContainer is what a pod's container says about how its image
// starts.
type workerdContainer struct {
	Args []string `json:"args"`
	Env  []struct {
		Name      string `json:"name"`
		Value     string `json:"value"`
		ValueFrom *struct {
			SecretKeyRef *struct {
				Name string `json:"name"`
			} `json:"secretKeyRef"`
		} `json:"valueFrom"`
	} `json:"env"`
	VolumeMounts []struct {
		MountPath string `json:"mountPath"`
		SubPath   string `json:"subPath"`
	} `json:"volumeMounts"`
	ReadinessProbe struct {
		HTTPGet struct {
			Path string `json:"path"`
			Port int    `json:"port"`
		} `json:"httpGet"`
	} `json:"readinessProbe"`
}

// workerdPod is the container of the one Deployment of the environment the
// build resolved under dist.
func workerdPod(t *testing.T, dist, environment string) workerdContainer {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dist, "stack", "notes-stack", environment, "environment.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env ir.ResolvedEnvironment
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatal(err)
	}
	var containers []workerdContainer
	for _, r := range env.Resources.Resources {
		if r.Type != "kubernetes:apps/v1:Deployment" {
			continue
		}
		var spec struct {
			Template struct {
				Spec struct {
					Containers []workerdContainer `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		}
		encoded, err := json.Marshal(r.Properties["spec"])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &spec); err != nil {
			t.Fatal(err)
		}
		containers = append(containers, spec.Template.Spec.Containers...)
	}
	if len(containers) != 1 {
		t.Fatalf("the environment runs %d containers, want one", len(containers))
	}
	return containers[0]
}

// variables are the container's, each it reads from a Secret with the value
// secrets gives that Secret; every one of secrets is read.
func (pod workerdContainer) variables(t *testing.T, secrets map[string]string) []string {
	t.Helper()
	var out []string
	read := map[string]bool{}
	for _, v := range pod.Env {
		value := v.Value
		if v.ValueFrom != nil && v.ValueFrom.SecretKeyRef != nil {
			name := v.ValueFrom.SecretKeyRef.Name
			secret, ok := secrets[name]
			if !ok {
				t.Fatalf("the pod reads the Secret %s", name)
			}
			value, read[name] = secret, true
		}
		out = append(out, v.Name+"="+value)
	}
	for name := range secrets {
		if !read[name] {
			t.Fatalf("the pod does not read the Secret %s: %+v", name, pod.Env)
		}
	}
	return out
}

// workerdImage is the image a bundle's Dockerfile builds, laid out under a
// directory, and its command.
type workerdImage struct {
	root            string
	entrypoint, cmd []string
}

// layOutWorkerdImage does in a directory what the bundle's Dockerfile does
// in an image: its COPY lines, over the /data its base has.
func layOutWorkerdImage(t *testing.T, bundle string) workerdImage {
	t.Helper()
	image := workerdImage{root: t.TempDir()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(filepath.Join(image.root, "data"), 0o755))
	dockerfile, err := os.ReadFile(filepath.Join(bundle, "Dockerfile"))
	must(err)
	for line := range strings.Lines(string(dockerfile)) {
		instruction, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch instruction {
		case "ENTRYPOINT":
			must(json.Unmarshal([]byte(rest), &image.entrypoint))
		case "CMD":
			must(json.Unmarshal([]byte(rest), &image.cmd))
		case "COPY":
			fields := strings.Fields(rest)
			from, to := bundle, filepath.Join(image.root, fields[len(fields)-1])
			if strings.HasPrefix(fields[0], "--from=") {
				from = image.root
			}
			from = filepath.Join(from, fields[len(fields)-2])
			info, err := os.Stat(from)
			must(err)
			if info.IsDir() {
				must(os.MkdirAll(to, 0o755))
				must(os.CopyFS(to, os.DirFS(from)))
				continue
			}
			data, err := os.ReadFile(from)
			must(err)
			must(os.MkdirAll(filepath.Dir(to), 0o755))
			must(os.WriteFile(to, data, 0o644))
		}
	}
	return image
}

// mount mounts the volume, a directory, where the container does, over what
// the image has there: like the kubelet, it makes each subPath, and a mount
// may be inside another.
func (image workerdImage) mount(t *testing.T, volume string, pod workerdContainer) {
	t.Helper()
	if len(pod.VolumeMounts) == 0 {
		t.Fatal("the pod mounts no volume")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, mount := range pod.VolumeMounts {
		source, target := filepath.Join(volume, mount.SubPath), filepath.Join(image.root, mount.MountPath)
		must(os.MkdirAll(source, 0o755))
		from, err := os.Stat(source)
		must(err)
		if at, err := os.Stat(target); err == nil && os.SameFile(at, from) {
			continue // The volume's own directory, mounted with its parent.
		}
		must(os.RemoveAll(target))
		must(os.Symlink(source, target))
	}
}

// start runs the image as a container with these arguments, which replace
// its CMD and follow its ENTRYPOINT, until it answers path, and returns the
// function that stops it as the kubelet does.
func (image workerdImage) start(t *testing.T, workerd string, args, env []string, port int, path string) func() {
	t.Helper()
	if len(args) == 0 {
		args = image.cmd
	}
	command := append(append([]string{}, image.entrypoint...), args...)
	if command[0] != "workerd" {
		t.Fatalf("the image runs %v, not workerd", command)
	}
	for i, arg := range command {
		if arg == "/data" || strings.HasPrefix(arg, "/app/") {
			command[i] = filepath.Join(image.root, arg)
		}
	}
	command = append(command[1:], "--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", port))
	log := new(syncBuffer)
	process := exec.Command(workerd, command...)
	process.Dir = filepath.Join(image.root, "app")
	process.Env = append(os.Environ(), env...)
	process.Stdout, process.Stderr = log, log
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- process.Wait() }()
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		_ = process.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = process.Process.Kill()
			t.Errorf("workerd did not stop on SIGTERM:\n%s", log)
		}
	}
	t.Cleanup(stop)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		select {
		case err := <-done:
			stopped = true
			t.Fatalf("workerd %s stopped before it served: %v\n%s", strings.Join(command, " "), err, log)
		default:
		}
		response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return stop
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("workerd does not answer %s:\n%s", path, log)
		}
	}
}

// TestWorkerdImageStartsOnKubernetes starts the image of a workerd
// environment of each isolateMode as its generated Deployment does, with
// the pod's arguments, variables and volume, under the runtime's pinned
// workerd: the image's files and command are the ones its Dockerfile
// names. It becomes ready, the admin hook takes the token of the Secret,
// and what it stores is there for the pod that replaces it. The image
// starts alone too, with no volume.
func TestWorkerdImageStartsOnKubernetes(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: it runs Bun and workerd")
	}
	const token = "workerd-kubernetes-token"
	values := func() string {
		return fmt.Sprintf("port: %d, kubernetes: { namespace: notes, imageRepository: registry.example.com/notes }", freePort(t))
	}
	schemasRoot, workerd := workerdNotes{
		apis:     []workerdNotesAPI{workerdD1API("note", true)},
		composed: values(), isolated: values(),
	}.project(t)
	dist := filepath.Join(schemasRoot, "dist")
	bun := func(dir string, args ...string) {
		t.Helper()
		command := exec.Command("bun", args...)
		command.Dir = dir
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("bun %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
		}
	}
	bun(dist, "install")

	for _, environment := range []string{"Composed", "Isolated"} {
		t.Run(environment, func(t *testing.T) {
			bundle := filepath.Join(dist, "workerd", "notes-stack", environment)
			bun(bundle, "bundle.ts", "./dist")

			pod := workerdPod(t, dist, environment)
			probe := pod.ReadinessProbe.HTTPGet
			variables := pod.variables(t, map[string]string{"notes-stack-workerd-migrate-token": token})

			layOutWorkerdImage(t, bundle).start(t, workerd, nil, nil, probe.Port, probe.Path)()

			volume := t.TempDir()
			image := layOutWorkerdImage(t, bundle)
			image.mount(t, volume, pod)
			origin := fmt.Sprintf("http://127.0.0.1:%d", probe.Port)
			stop := image.start(t, workerd, pod.Args, variables, probe.Port, probe.Path)
			hook := origin + "/__superschematic/admin/d1-migrate"
			statements := `{"binding":"NOTES_DB_DATABASE","statements":["CREATE TABLE note (id TEXT PRIMARY KEY, title TEXT NOT NULL)","INSERT INTO note VALUES ('a', 'kept')"]}`
			if status, _, body := request(t, http.MethodPost, hook, statements, map[string]string{"Authorization": "Bearer " + token}); status != http.StatusOK {
				t.Fatalf("the admin hook answered %d %s", status, body)
			}
			stop()

			// The next pod has the volume, and the image's own files.
			next := layOutWorkerdImage(t, bundle)
			next.mount(t, volume, pod)
			next.start(t, workerd, pod.Args, variables, probe.Port, probe.Path)
			if status, _, body := request(t, http.MethodGet, origin+"/api/notes", "", nil); status != http.StatusOK || !bytes.Contains(body, []byte(`"notes":1`)) {
				t.Errorf("the pod that replaced the first one answered GET /api/notes with %d %s", status, body)
			}
		})
	}
}
