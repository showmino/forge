// Package envtest holds fakes for preview environment tests: a Kubernetes
// clientset with forge-api's pull secret, a dynamic client that knows
// HTTPRoutes, GitHub and a registry. Only tests import it.
package envtest

import (
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/showmino/forge/internal/github"
	"github.com/showmino/forge/internal/registry"
)

// HTTPRoutes is the Gateway API HTTPRoute resource.
var HTTPRoutes = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}

// Applications is the Argo CD Application resource.
var Applications = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// PullSecretJSON is the .dockerconfigjson of the fake pull secret forge/mino-ghcr.
var PullSecretJSON = []byte(`{"auths":{"ghcr.io":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("bot:s3cret")) + `"}}}`)

// Kube returns a fake clientset holding objs and the pull secret forge/mino-ghcr.
func Kube(objs ...runtime.Object) *fake.Clientset {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mino-ghcr", Namespace: "forge"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: PullSecretJSON},
	}
	return fake.NewClientset(append([]runtime.Object{secret}, objs...)...)
}

// Databases is the CloudNativePG Cluster resource.
var Databases = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}

// Dynamic returns a fake dynamic client that knows HTTPRoutes, Argo CD
// Applications and CloudNativePG clusters.
func Dynamic() *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{HTTPRoutes: "HTTPRouteList", Applications: "ApplicationList", Databases: "ClusterList"})
}

// GitHub is an in-memory GitHub: refs, files and Actions runs.
type GitHub struct {
	mu sync.Mutex
	// Refs maps a ref to its commit SHA.
	Refs map[string]string
	// Files maps "<sha>:<path>" to content.
	Files map[string][]byte
	// Runs maps a SHA to its runs, newest first.
	Runs map[string][]github.WorkflowRun
}

func (g *GitHub) ResolveRef(_ context.Context, _, _, ref string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sha, ok := g.Refs[ref]; ok {
		return sha, nil
	}
	for _, sha := range g.Refs {
		if sha == ref { // a commit some ref points at, as GitHub resolves SHAs
			return sha, nil
		}
	}
	return "", fmt.Errorf("ref %s: %w", ref, github.ErrNotFound)
}

func (g *GitHub) FileAt(_ context.Context, _, _, path, ref string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if data, ok := g.Files[ref+":"+path]; ok {
		return data, nil
	}
	return nil, fmt.Errorf("%s at %s: %w", path, ref, github.ErrNotFound)
}

func (g *GitHub) RunsFor(_ context.Context, _, _, sha string) ([]github.WorkflowRun, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]github.WorkflowRun(nil), g.Runs[sha]...), nil
}

// SetRuns replaces the runs of sha.
func (g *GitHub) SetRuns(sha string, runs []github.WorkflowRun) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.Runs == nil {
		g.Runs = map[string][]github.WorkflowRun{}
	}
	g.Runs[sha] = runs
}

// Images is an in-memory registry.
type Images struct {
	mu      sync.Mutex
	present map[string]bool
	// digests are the digests AddDigest gave images, by name and by
	// <host>/<repo>@<digest>.
	digests map[string]string
	// users are the users SetUser gave images, by digest.
	users map[string]string
}

// SetUser makes the image with digest (or the image named so) run as user
// ("" is root, as an image without a USER). An image SetUser did not name runs as 65532, a non-root
// user, so that tests about something else need not name one.
func (i *Images) SetUser(digest, user string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.users == nil {
		i.users = map[string]string{}
	}
	i.users[digest] = user
}

// User answers like a registry for image (host/repo@digest or a name
// AddDigest gave): the user SetUser gave its digest, or the image itself
// (SetUser(image, user) for an image Add made, such as a CI build).
func (i *Images) User(_ context.Context, image string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if u, ok := i.users[image]; ok {
		return u, nil
	}
	d, ok := i.digests[image]
	if !ok {
		return "", fmt.Errorf("%s: %w", image, registry.ErrNotFound)
	}
	if u, ok := i.users[d]; ok {
		return u, nil
	}
	return "65532", nil
}

// AddDigest makes image (in full, host/repo:tag) exist with digest.
func (i *Images) AddDigest(image, digest string) {
	i.Add(image)
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.digests == nil {
		i.digests = map[string]string{}
	}
	i.digests[image] = digest
	if at := strings.LastIndex(image, ":"); at > strings.LastIndex(image, "/") {
		i.digests[image[:at]+"@"+digest] = digest
	}
}

// Digest answers like a registry: the digest AddDigest gave image, or
// registry.ErrNotFound.
func (i *Images) Digest(_ context.Context, image string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if d, ok := i.digests[image]; ok {
		return d, nil
	}
	return "", fmt.Errorf("%s: %w", image, registry.ErrNotFound)
}

// Add makes image exist.
func (i *Images) Add(image string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.present == nil {
		i.present = map[string]bool{}
	}
	i.present[image] = true
}

func (i *Images) Exists(_ context.Context, image string) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.present[image], nil
}

// MarkAvailable plays the Deployment controller until ctx ends: every
// Deployment outside the namespaces skip selects becomes available.
func MarkAvailable(ctx context.Context, kube kubernetes.Interface, skip func(namespace string) bool) {
	t := time.NewTicker(5 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		list, err := kube.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
		if err != nil {
			continue
		}
		for i := range list.Items {
			d := &list.Items[i]
			if d.Status.AvailableReplicas > 0 || (skip != nil && skip(d.Namespace)) {
				continue
			}
			d.Status.AvailableReplicas, d.Status.ReadyReplicas = 1, 1
			_, _ = kube.AppsV1().Deployments(d.Namespace).UpdateStatus(ctx, d, metav1.UpdateOptions{})
		}
	}
}

type repoCommit struct {
	sha     string
	files   map[string][]byte
	message string
	time    time.Time
}

// Repo is an in-memory git repo with one branch, shaped like
// github.RepoFiles. Commit n has SHA %040x of n; commit 0 is empty. It is
// safe for concurrent use.
type Repo struct {
	mu      sync.Mutex
	commits []repoCommit // commits[0] is the empty initial state, added lazily
	// BeforeCommit, when set, runs once before the next CommitFile, so a test
	// can push as a racing writer. It runs without the repo's lock held.
	BeforeCommit func()
}

func (r *Repo) init() {
	if len(r.commits) == 0 {
		r.commits = []repoCommit{{sha: fmt.Sprintf("%040x", 0), files: map[string][]byte{}}}
	}
}

func (r *Repo) find(ref string) (repoCommit, bool) {
	r.init()
	if ref == "" || ref == "main" {
		return r.commits[len(r.commits)-1], true
	}
	for _, c := range r.commits {
		if c.sha == ref {
			return c, true
		}
	}
	return repoCommit{}, false
}

func (r *Repo) push(p string, content []byte, message string) string {
	r.init()
	head := r.commits[len(r.commits)-1]
	files := make(map[string][]byte, len(head.files)+1)
	for k, v := range head.files {
		files[k] = v
	}
	files[p] = append([]byte(nil), content...)
	sha := fmt.Sprintf("%040x", len(r.commits))
	r.commits = append(r.commits, repoCommit{sha: sha, files: files, message: message, time: time.Now()})
	return sha
}

// Read returns path at ref ("" or "main" is the head).
func (r *Repo) Read(_ context.Context, p, ref string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.find(ref)
	if !ok {
		return nil, fmt.Errorf("commit %s: %w", ref, github.ErrNotFound)
	}
	data, ok := c.files[p]
	if !ok {
		return nil, fmt.Errorf("%s at %s: %w", p, ref, github.ErrNotFound)
	}
	return append([]byte(nil), data...), nil
}

// Head returns the head commit and its tree, which is the same id.
func (r *Repo) Head(_ context.Context) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, _ := r.find("")
	return c.sha, c.sha, nil
}

// CommitFile commits path on parent, which must be the head.
func (r *Repo) CommitFile(_ context.Context, parent, _, p string, content []byte, message string) (string, error) {
	r.mu.Lock()
	hook := r.BeforeCommit
	r.BeforeCommit = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if head, _ := r.find(""); head.sha != parent {
		return "", github.ErrNotFastForward
	}
	return r.push(p, content, message), nil
}

// DeleteFile commits the removal of path on parent, which must be the head.
func (r *Repo) DeleteFile(_ context.Context, parent, _, p, message string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	head := r.commits[len(r.commits)-1]
	if head.sha != parent {
		return "", github.ErrNotFastForward
	}
	if _, ok := head.files[p]; !ok {
		return "", fmt.Errorf("%s: %w", p, github.ErrNotFound)
	}
	files := make(map[string][]byte, len(head.files))
	for k, v := range head.files {
		if k != p {
			files[k] = v
		}
	}
	sha := fmt.Sprintf("%040x", len(r.commits))
	r.commits = append(r.commits, repoCommit{sha: sha, files: files, message: message, time: time.Now()})
	return sha, nil
}

// CommitFiles commits files in one commit on parent, which must be the
// head; a nil content removes the path, which must then exist.
func (r *Repo) CommitFiles(_ context.Context, parent, _ string, files map[string][]byte, message string) (string, error) {
	r.mu.Lock()
	hook := r.BeforeCommit
	r.BeforeCommit = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	head := r.commits[len(r.commits)-1]
	if head.sha != parent {
		return "", github.ErrNotFastForward
	}
	next := make(map[string][]byte, len(head.files)+len(files))
	for k, v := range head.files {
		next[k] = v
	}
	for p, c := range files {
		if c == nil {
			if _, ok := next[p]; !ok {
				return "", fmt.Errorf("%s: %w", p, github.ErrNotFound)
			}
			delete(next, p)
			continue
		}
		next[p] = c
	}
	sha := fmt.Sprintf("%040x", len(r.commits))
	r.commits = append(r.commits, repoCommit{sha: sha, files: next, message: message, time: time.Now()})
	return sha, nil
}

// History returns the commits that changed path, newest first.
func (r *Repo) History(_ context.Context, p string, limit int) ([]github.CommitInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	var out []github.CommitInfo
	for i := len(r.commits) - 1; i > 0 && len(out) < limit; i-- {
		cur, hasCur := r.commits[i].files[p]
		prev, hasPrev := r.commits[i-1].files[p]
		if hasCur && (!hasPrev || string(cur) != string(prev)) {
			out = append(out, github.CommitInfo{SHA: r.commits[i].sha, Message: r.commits[i].message, Time: r.commits[i].time})
		}
	}
	return out, nil
}

// Push commits path on the head as an outside writer and returns the commit.
func (r *Repo) Push(p string, content []byte, message string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.push(p, content, message)
}

// List returns the names of the files directly in dir at the head, as
// github.RepoFiles.List does.
func (r *Repo) List(_ context.Context, dir string) ([]string, error) {
	_, paths := r.files()
	var names []string
	for _, p := range paths {
		if name, ok := strings.CutPrefix(p, dir+"/"); ok && !strings.Contains(name, "/") {
			names = append(names, name)
		}
	}
	return names, nil
}

// files returns the head commit and a snapshot of its paths.
func (r *Repo) files() (string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, _ := r.find("")
	paths := make([]string, 0, len(c.files))
	for p := range c.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return c.sha, paths
}

// Argo plays Argo CD until Run's ctx ends: for every
// services/<svc>/<env>/values.yaml at the repo head it makes namespace
// <svc>-<env> and, Lag after first seeing that head, marks Application
// <svc>-<env> synced to it. An Application whose values file is gone from
// the head is removed, Lag after that head was first seen, as the
// ApplicationSet does; its namespace stays, as in Argo CD.
type Argo struct {
	Kube      kubernetes.Interface
	Dynamic   dynamic.Interface
	Repo      *Repo
	Namespace string
	// Unhealthy maps "<svc>-<env>" to the container waiting reason of its
	// Degraded app: like Argo CD 3.x it sets no health message, and the
	// reason is on a pod <svc>-0 (label app=<svc>) in the namespace.
	Unhealthy map[string]string
	// once is Unhealthy for the next head of an app only (SetUnhealthyOnce).
	once map[string]string
	// Lag is how long Argo takes to notice a new head; change it while
	// running with SetLag.
	Lag time.Duration
	// Refused maps an app's name to the message Argo CD gives when its
	// project does not allow one of the chart's objects; the app then never
	// syncs. Set it before Run. Like Argo CD, the message is on the refused
	// resource in operationState.syncResult, and the sync's own message says
	// only that tasks were not valid.
	Refused map[string]string
	// StaleRefusal maps an app's name to such a message from an earlier sync
	// of another revision, still in its operationState while the app syncs
	// and is healthy.
	StaleRefusal map[string]string

	mu sync.Mutex
}

// SetUnhealthy makes the app name ("<svc>-<env>") Degraded with the
// container waiting reason, or healthy again with "".
func (a *Argo) SetUnhealthy(name, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Unhealthy == nil {
		a.Unhealthy = map[string]string{}
	}
	if reason == "" {
		delete(a.Unhealthy, name)
		return
	}
	a.Unhealthy[name] = reason
}

// SetUnhealthyOnce makes the next head Argo syncs for the app name
// Degraded with the reason, and the heads after it healthy again: a new
// version that fails, and the version before it that runs when it is put
// back.
func (a *Argo) SetUnhealthyOnce(name, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.once == nil {
		a.once = map[string]string{}
	}
	a.once[name] = reason
}

// SetLag changes Lag; it applies to heads Argo has not synced yet.
func (a *Argo) SetLag(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Lag = d
}

func (a *Argo) lag() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Lag
}

// Run blocks until ctx ends.
func (a *Argo) Run(ctx context.Context) {
	t := time.NewTicker(5 * time.Millisecond)
	defer t.Stop()
	seen := map[string]time.Time{} // head -> first seen
	synced := map[string]string{}  // app -> head last written
	from := map[string]string{}    // app -> the file it comes from
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		head, paths := a.Repo.files()
		if _, ok := seen[head]; !ok {
			seen[head] = time.Now()
		}
		if time.Since(seen[head]) >= a.lag() {
			for name := range synced {
				if slices.Contains(paths, from[name]) {
					continue
				}
				err := a.Dynamic.Resource(Applications).Namespace(a.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
				if err == nil || apierrors.IsNotFound(err) {
					delete(synced, name)
				}
			}
		}
		for _, p := range paths {
			parts := strings.Split(p, "/")
			var name string
			switch {
			// An infrastructure repo's folder is forge-infrastructure's app.
			case len(parts) == 3 && parts[0] == "infrastructure" && parts[2] == "target.yaml":
				name = parts[1] + "-infrastructure"
			case len(parts) == 3 && parts[0] == "repositories" && parts[2] == "rules.yaml":
				name = parts[1] + "-repository"
			// values.yaml is forge-services' app, chart.json forge-charts'.
			case len(parts) == 4 && parts[0] == "services" && (path.Base(p) == "values.yaml" || path.Base(p) == "chart.json"):
				svc, env := parts[1], parts[2]
				name = svc + "-" + env
				if path.Base(p) == "chart.json" {
					name += "-chart"
				} else {
					a.ensureNamespace(ctx, name, svc, env)
				}
			default:
				continue
			}
			from[name] = p
			if time.Since(seen[head]) < a.lag() || synced[name] == head {
				continue
			}
			if a.sync(ctx, name, head) == nil {
				synced[name] = head
			}
		}
	}
}

func (a *Argo) ensureNamespace(ctx context.Context, name, svc, env string) {
	_, err := a.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: name,
		Labels: map[string]string{
			"app.kubernetes.io/managed-by": "forge",
			"forge.dev/service":            svc,
			"forge.dev/deploy-env":         env,
		},
	}}, metav1.CreateOptions{})
	_ = err // AlreadyExists is the steady state
}

// ensurePod creates the pod whose container waits with reason, once.
func (a *Argo) ensurePod(ctx context.Context, name, reason string) {
	svc := name[:strings.LastIndex(name, "-")] // envs have no hyphen
	_, err := a.Kube.CoreV1().Pods(name).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: svc + "-0", Namespace: name, Labels: map[string]string{"app": svc}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: svc, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
		}}},
	}, metav1.CreateOptions{})
	_ = err // AlreadyExists is the steady state
}

func (a *Argo) sync(ctx context.Context, name, head string) error {
	health := map[string]any{"status": "Healthy"}
	a.mu.Lock()
	reason, bad := a.Unhealthy[name]
	if r, ok := a.once[name]; ok && !bad {
		reason, bad = r, true
		delete(a.once, name)
	}
	a.mu.Unlock()
	refused := a.Refused[name]
	if bad {
		health = map[string]any{"status": "Degraded"}
		a.ensurePod(ctx, name, reason)
	}
	status := map[string]any{
		"sync":   map[string]any{"status": "Synced", "revisions": []any{"chart", head}},
		"health": health,
	}
	failed := func(msg string, revs []any) map[string]any {
		return map[string]any{
			"phase": "Failed", "message": "one or more synchronization tasks are not valid",
			"syncResult": map[string]any{
				"revisions": revs,
				"resources": []any{map[string]any{"kind": "ClusterRole", "name": "x", "status": "SyncFailed", "message": msg}},
			},
		}
	}
	if refused != "" {
		status = map[string]any{
			"sync":           map[string]any{"status": "OutOfSync", "revisions": []any{"chart", head}},
			"health":         map[string]any{"status": "Missing"},
			"operationState": failed(refused, []any{"chart", head}),
		}
	}
	if stale := a.StaleRefusal[name]; stale != "" {
		status["operationState"] = failed(stale, []any{"chart", "0000000000000000000000000000000000000001"})
	}
	apps := a.Dynamic.Resource(Applications).Namespace(a.Namespace)
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": name, "namespace": a.Namespace,
			"labels": map[string]any{"app.kubernetes.io/managed-by": "forge"}},
		"status": status,
	}}
	_, err := apps.Create(ctx, app, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	cur, err := apps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	cur.Object["status"] = status
	_, err = apps.Update(ctx, cur, metav1.UpdateOptions{})
	return err
}
