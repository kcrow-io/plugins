package memory

import (
	"testing"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
)

var _ stub.SynchronizeInterface = (*Plugin)(nil)

func TestKubepodsHigh(t *testing.T) {
	p := New()
	for limit, want := range map[int64]int64{
		500 << 20:   400 << 20,
		42949873664: 42740158464, // node-3: reduction capped at 200 MiB
	} {
		if got := p.kubepodsHigh(limit); got != want {
			t.Errorf("limit %d: got %d, want %d", limit, got, want)
		}
	}
}

func TestSyncRoot(t *testing.T) {
	p := New()
	p.config.ExcludeNamespaces = []string{"excluded"}
	pods := []*api.PodSandbox{{Id: "a", Namespace: "excluded"}, {Id: "b", Namespace: "app"}}
	containers := []*api.Container{
		{PodSandboxId: "a", Linux: &api.LinuxContainer{CgroupsPath: "/kubepods/pod1"}},
		{PodSandboxId: "unknown", Linux: &api.LinuxContainer{CgroupsPath: "/kubepods/pod2"}},
		{PodSandboxId: "b"},
		{PodSandboxId: "b", Linux: &api.LinuxContainer{CgroupsPath: "/system.slice/test.scope"}},
	}
	if root := p.syncRoot(pods, containers); root != "" {
		t.Fatalf("unexpected root %q", root)
	}
	for path, want := range map[string]string{
		"kubepods-burstable-pod123.slice:cri-containerd:abc": "kubepods.slice",
		"/kubepods/burstable/pod123/abc":                     "kubepods",
	} {
		ctr := &api.Container{PodSandboxId: "b", Linux: &api.LinuxContainer{CgroupsPath: path}}
		if got := p.syncRoot(pods, append(containers, ctr)); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}
