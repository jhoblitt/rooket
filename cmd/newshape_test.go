package cmd

import (
	"io"
	"testing"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/vm"
)

// The commands after a block setup build the cluster it set disks up for, but
// one for a cluster that is whole does not change what that was created with.
func TestRecordNewShape(t *testing.T) {
	old := clusterShape{Workers: 3, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.DualStack}
	asked := clusterShape{Workers: 2, DiskCount: 2, IQNDate: "2004-01"}
	with := func(f cluster.IPFamily) clusterShape { s := asked; s.IPFamily = f; return s }
	for _, tt := range []struct {
		name            string
		recorded, whole bool
		want            clusterShape
	}{
		{name: "a new cluster", want: with(cluster.IPv4)},
		{name: "a cluster not created since", recorded: true, want: with(cluster.DualStack)},
		{name: "a whole cluster", recorded: true, whole: true, want: old},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if tt.recorded {
				if err := writeShape("c1", old); err != nil {
					t.Fatal(err)
				}
			}
			if tt.whole {
				kc, err := kubeconfigPath("c1")
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, kc, "")
			}
			if err := recordNewShape("c1", asked); err != nil {
				t.Fatal(err)
			}
			if got, ok := readShape("c1"); !ok || got != tt.want {
				t.Errorf("recorded shape = %+v, %v; want %+v", got, ok, tt.want)
			}
		})
	}
}

// The host's kubeconfig lost by itself says nothing of the cluster in the VM.
// With another shape recorded over that cluster's own, the next up without
// flags would delete it to build the other.
func TestUpVMKeepsTheShapeOfAClusterInTheGuest(t *testing.T) {
	old := clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.IPv4}
	asked := old
	asked.Workers = 2
	for _, tt := range []struct {
		name        string
		noGuestKC   bool
		down, never bool
		early, want clusterShape // before the VM starts, and in the end
	}{
		{name: "the guest holds the cluster and refuses the change", early: old, want: old},
		{name: "the guest holds none", noGuestKC: true, early: old, want: asked},
		{name: "taken down", down: true, early: asked, want: asked},
		{name: "never logged in to", never: true, noGuestKC: true, early: asked, want: asked},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			r := recordedVM
			r.Down, r.NeverLoggedIn = tt.down, tt.never
			existingVM(t, "c1", r)
			f.setDomain("c1", vm.ShutOff, true)
			if err := writeShape("c1", old); err != nil {
				t.Fatal(err)
			}
			healthy := healthyGuest(t)
			f.guest = halfGuest(func(cmd string) (fakeGuestReply, bool) {
				if args, ok := guestRooketArgs(cmd); ok && args[0] == "block" {
					return fakeGuestReply{err: &vm.ExitError{Code: 1}}, true
				}
				if cmd == guestKubeconfigProbe("c1") && tt.noGuestKC {
					return fakeGuestReply{stdout: "missing\n"}, true
				}
				r := healthy.answer(cmd)
				return r, r != (fakeGuestReply{})
			})
			half := upHalfC1()
			half.block, half.workers, half.diskCount, half.iqnDate, half.ipFamily = true, 2, 1, "2003-01", cluster.IPv4
			u := &upVM{half: half, requestedPort: 5007}
			check := func(when string, want clusterShape) {
				t.Helper()
				if got, ok := readShape("c1"); !ok || got != want {
					t.Errorf("%s the recorded shape is %+v, %v; want %+v", when, got, ok, want)
				}
			}
			if err := u.start(io.Discard); err != nil {
				t.Fatal(err)
			}
			check("before the guest is asked", tt.early)
			if err := u.create(io.Discard); err == nil {
				t.Fatal("create succeeded")
			}
			check("in the end", tt.want)
		})
	}
}

// As in a VM, a kind cluster without its kubeconfig may still be there.
func TestKindClusterKeepsShape(t *testing.T) {
	old := clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.DualStack}
	asked := clusterShape{Workers: 2, DiskCount: 1, IQNDate: "2003-01"}
	for _, tt := range []struct {
		name     string
		host     downHost
		recorded bool
		ask      clusterShape
		want     bool
	}{
		{name: "listed", host: downHost{live: []string{"c1"}}, recorded: true, ask: asked, want: true},
		{name: "the engine does not answer", host: downHost{kindFails: true}, recorded: true, ask: asked, want: true},
		{name: "gone", recorded: true, ask: asked},
		{name: "listed, in the shape it has", host: downHost{live: []string{"c1"}}, recorded: true,
			ask: clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"}},
		{name: "no record", host: downHost{live: []string{"c1"}}, ask: asked},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			stubDownHost(t, tt.host)
			if tt.recorded {
				if err := writeShape("c1", old); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := kindClusterKeepsShape("c1", tt.ask); err != nil || got != tt.want {
				t.Errorf("kindClusterKeepsShape = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}
