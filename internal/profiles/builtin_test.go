package profiles

import (
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestBuiltInProfilesLoad(t *testing.T) {
	// With an empty user directory, List returns exactly the built-ins.
	builtIns, err := List(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(builtIns) == 0 {
		t.Fatal("List found no built-in profiles")
	}
	for _, p := range builtIns {
		t.Run(p.Name, func(t *testing.T) {
			if !p.BuiltIn {
				t.Error("want BuiltIn")
			}
			if p.Description == "" {
				t.Error("want a description")
			}
			if len(p.Templates) == 0 && len(p.Values) == 0 {
				t.Error("want at least one template or values overlay")
			}
			for chart, overlay := range p.Values {
				if len(overlay) == 0 {
					t.Errorf("%s has an empty values overlay", chart)
				}
			}
			for file, data := range p.Templates {
				if !strings.Contains(string(data), "kind:") {
					t.Errorf("%s has no kind: %q", file, data)
				}
			}
		})
	}
}

func TestRBDProfileHasNoValuesOverlay(t *testing.T) {
	p, err := Load(t.TempDir(), "rbd")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Values) != 0 {
		t.Errorf("rbd should rely on the chart's default block pool, got %#v", p.Values)
	}
}

func TestNFSProfileEnablesTheDriver(t *testing.T) {
	p, err := Load(t.TempDir(), "nfs")
	if err != nil {
		t.Fatal(err)
	}
	drivers, ok := p.Values["ceph-csi-drivers"]["drivers"].(map[string]any)
	if !ok {
		t.Fatalf("values = %#v", p.Values)
	}
	if drivers["nfs"].(map[string]any)["enabled"] != true {
		t.Errorf("nfs driver not enabled: %#v", drivers["nfs"])
	}
}

// TestHostNetworkProfileSetsNetworkProvider pins that the host-network
// profile adds no templates and overlays only the cluster chart, setting its
// network provider to "host", since a librados client on the host can only
// reach mons and OSDs that bind the node's network rather than a pod IP.
func TestHostNetworkProfileSetsNetworkProvider(t *testing.T) {
	p, err := Load(t.TempDir(), "host-network")
	if err != nil {
		t.Fatal(err)
	}

	if len(p.Templates) != 0 {
		t.Errorf("p.Templates = %#v, want none", p.Templates)
	}
	if len(p.Values) != 1 {
		t.Fatalf("p.Values = %#v, want exactly one chart", p.Values)
	}
	if _, ok := p.Values["rook-ceph-cluster"]; !ok {
		t.Fatalf("p.Values = %#v, want the rook-ceph-cluster chart", p.Values)
	}

	spec, ok := p.Values["rook-ceph-cluster"]["cephClusterSpec"].(map[string]any)
	if !ok {
		t.Fatalf("values = %#v", p.Values)
	}
	network, ok := spec["network"].(map[string]any)
	if !ok {
		t.Fatalf("cephClusterSpec.network = %#v", spec["network"])
	}
	if network["provider"] != "host" {
		t.Errorf("cephClusterSpec.network.provider = %#v, want %q", network["provider"], "host")
	}
}

// TestDualStackProfileSetsDualStackOnly pins that the dual-stack profile turns
// on the CephCluster's dualStack, drops the single ipFamily that would name
// one family beside it, and touches nothing else: it is listed together with
// host-network, whose network.provider a wider overlay would replace.
func TestDualStackProfileSetsDualStackOnly(t *testing.T) {
	p, err := Load(t.TempDir(), "dual-stack")
	if err != nil {
		t.Fatal(err)
	}

	if len(p.Templates) != 0 {
		t.Errorf("p.Templates = %#v, want none", p.Templates)
	}
	want := map[string]map[string]any{
		"rook-ceph-cluster": {
			"cephClusterSpec": map[string]any{
				"network": map[string]any{"dualStack": true, "ipFamily": nil},
			},
		},
	}
	if !reflect.DeepEqual(p.Values, want) {
		t.Errorf("p.Values = %#v, want %#v", p.Values, want)
	}
}

// TestNFSProfileStorageClassMatchesDriverName pins that the nfs profile's
// StorageClass provisioner and its ceph-csi-drivers overlay's driver name
// agree, rather than hardcoding either literal: they registered a driver
// under one name while the StorageClass provisioner pointed at another,
// which pends every PVC forever.
func TestNFSProfileStorageClassMatchesDriverName(t *testing.T) {
	p, err := Load(t.TempDir(), "nfs")
	if err != nil {
		t.Fatal(err)
	}

	drivers, ok := p.Values["ceph-csi-drivers"]["drivers"].(map[string]any)
	if !ok {
		t.Fatalf("values = %#v", p.Values)
	}
	nfs, ok := drivers["nfs"].(map[string]any)
	if !ok {
		t.Fatalf("drivers.nfs = %#v", drivers["nfs"])
	}
	driverName, ok := nfs["name"].(string)
	if !ok || driverName == "" {
		t.Fatalf("drivers.nfs.name = %#v, want a non-empty string", nfs["name"])
	}

	var sc struct {
		Provisioner string `yaml:"provisioner"`
	}
	tmpl, ok := p.Templates["20-storageclass.yaml"]
	if !ok {
		t.Fatalf("no 20-storageclass.yaml template, have %v", p.Templates)
	}
	if err := yaml.Unmarshal(tmpl, &sc); err != nil {
		t.Fatalf("parse 20-storageclass.yaml: %v", err)
	}

	if sc.Provisioner != driverName {
		t.Errorf("StorageClass provisioner %q does not match ceph-csi-drivers nfs driver name %q", sc.Provisioner, driverName)
	}
}
