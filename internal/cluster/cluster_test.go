package cluster

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestGenerateConfigMountsUdevWithDisks(t *testing.T) {
	cfg := Config{
		Name:    "rook",
		Workers: 2,
		WorkerDisks: map[int][]Disk{
			0: {{HostPath: "/dev/sdb", ContainerPath: "/dev/sdb"}},
		},
	}
	out, err := GenerateConfig(cfg)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}
	got := string(out)

	if !strings.Contains(got, "hostPath: /run/udev") {
		t.Errorf("expected /run/udev mount for a worker with disks; got:\n%s", got)
	}
	if !strings.Contains(got, "hostPath: /dev/sdb") {
		t.Errorf("expected the disk mount to be preserved; got:\n%s", got)
	}
}

// renderedKindConfig is the part of a rendered kind config the IP family
// decides, plus the nodes, which a block rendered in the wrong place would
// swallow.
type renderedKindConfig struct {
	Networking *struct {
		IPFamily      string `yaml:"ipFamily"`
		PodSubnet     string `yaml:"podSubnet"`
		ServiceSubnet string `yaml:"serviceSubnet"`
	} `yaml:"networking"`
	Nodes []struct {
		Role string `yaml:"role"`
	} `yaml:"nodes"`
}

func renderKindConfig(t *testing.T, family IPFamily) renderedKindConfig {
	t.Helper()
	out, err := GenerateConfig(Config{Name: "rook", Workers: 2, IPFamily: family})
	if err != nil {
		t.Fatalf("GenerateConfig(%q): %v", family, err)
	}
	var got renderedKindConfig
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("GenerateConfig(%q) rendered YAML that does not parse: %v\n%s", family, err, out)
	}
	if len(got.Nodes) != 3 {
		t.Fatalf("GenerateConfig(%q) rendered %d nodes, want the control-plane and 2 workers:\n%s", family, len(got.Nodes), out)
	}
	return got
}

// An IPv4 cluster is what kind builds from a config with no networking block,
// and what every cluster made before --ip-family was built from.
func TestGenerateConfigLeavesIPv4ToKind(t *testing.T) {
	for _, family := range []IPFamily{"", IPv4} {
		if got := renderKindConfig(t, family); got.Networking != nil {
			t.Errorf("GenerateConfig(%q) rendered a networking block %+v, want none", family, *got.Networking)
		}
	}
}

func TestGenerateConfigDualStack(t *testing.T) {
	got := renderKindConfig(t, DualStack)
	if got.Networking == nil || got.Networking.IPFamily != "dual" {
		t.Fatalf("networking = %+v, want ipFamily dual", got.Networking)
	}
	// kind's own dual-stack subnets list IPv4 first, which is the primary
	// family this value promises.
	if got.Networking.PodSubnet != "" || got.Networking.ServiceSubnet != "" {
		t.Errorf("networking = %+v, want the subnets left to kind's defaults", *got.Networking)
	}
}

// kind takes a dual-stack cluster's primary family from the family of the
// first subnet in each list.
func TestGenerateConfigDualStackIPv6ListsIPv6First(t *testing.T) {
	got := renderKindConfig(t, DualStackIPv6)
	if got.Networking == nil || got.Networking.IPFamily != "dual" {
		t.Fatalf("networking = %+v, want ipFamily dual", got.Networking)
	}
	for name, subnets := range map[string]string{
		"podSubnet":     got.Networking.PodSubnet,
		"serviceSubnet": got.Networking.ServiceSubnet,
	} {
		cidrs := strings.Split(subnets, ",")
		if len(cidrs) != 2 {
			t.Errorf("%s = %q, want two subnets", name, subnets)
			continue
		}
		first, err := netip.ParsePrefix(cidrs[0])
		if err != nil {
			t.Errorf("%s = %q: %v", name, subnets, err)
			continue
		}
		second, err := netip.ParsePrefix(cidrs[1])
		if err != nil {
			t.Errorf("%s = %q: %v", name, subnets, err)
			continue
		}
		if !first.Addr().Is6() || !second.Addr().Is4() {
			t.Errorf("%s = %q, want an IPv6 subnet then an IPv4 one", name, subnets)
		}
	}
}

// IPv6Primary is what deploy tells Rook about the cluster, so it has to agree
// with the subnet order the kind config was rendered with.
func TestIPv6PrimaryFollowsTheRenderedSubnetOrder(t *testing.T) {
	for _, family := range IPFamilies {
		got := renderKindConfig(t, family)
		// No subnets rendered leaves kind's own, which list IPv4 first.
		ipv6First := false
		if got.Networking != nil && got.Networking.ServiceSubnet != "" {
			first, _, _ := strings.Cut(got.Networking.ServiceSubnet, ",")
			prefix, err := netip.ParsePrefix(first)
			if err != nil {
				t.Fatalf("%s: serviceSubnet %q: %v", family, got.Networking.ServiceSubnet, err)
			}
			ipv6First = prefix.Addr().Is6()
		}
		if family.IPv6Primary() != ipv6First {
			t.Errorf("%s: IPv6Primary() = %v, but the kind config lists an IPv6 Service subnet first: %v",
				family, family.IPv6Primary(), ipv6First)
		}
	}
}

func TestGenerateConfigRefusesAnUnknownIPFamily(t *testing.T) {
	_, err := GenerateConfig(Config{Name: "rook", Workers: 1, IPFamily: "ipv6"})
	if err == nil || !strings.Contains(err.Error(), `"ipv6"`) {
		t.Errorf("GenerateConfig with IP family ipv6 = %v, want a refusal naming it", err)
	}
}

func TestParseIPFamily(t *testing.T) {
	for _, family := range IPFamilies {
		if got, err := ParseIPFamily(string(family)); err != nil || got != family {
			t.Errorf("ParseIPFamily(%q) = (%q, %v), want (%q, nil)", family, got, err, family)
		}
	}
	for _, s := range []string{"", "ipv6", "DUAL", "dual-ipv4"} {
		_, err := ParseIPFamily(s)
		if err == nil {
			t.Errorf("ParseIPFamily(%q) = nil error, want a refusal", s)
			continue
		}
		// The refusal is all a user sees of a mistyped --ip-family, so it has
		// to say what would have been accepted.
		for _, family := range IPFamilies {
			if !strings.Contains(err.Error(), string(family)) {
				t.Errorf("ParseIPFamily(%q) = %q, which does not offer %q", s, err, family)
			}
		}
	}
}

func TestGenerateConfigNoUdevWithoutDisks(t *testing.T) {
	out, err := GenerateConfig(Config{Name: "rook", Workers: 2})
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}
	if strings.Contains(string(out), "/run/udev") {
		t.Errorf("did not expect /run/udev mount when no worker has disks; got:\n%s", out)
	}
}

func TestGenerateConfigAPIServerPort(t *testing.T) {
	type apiConfig struct {
		Networking *struct {
			IPFamily         string `yaml:"ipFamily"`
			PodSubnet        string `yaml:"podSubnet"`
			ServiceSubnet    string `yaml:"serviceSubnet"`
			APIServerAddress string `yaml:"apiServerAddress"`
			APIServerPort    int    `yaml:"apiServerPort"`
		} `yaml:"networking"`
		Patches    []string `yaml:"kubeadmConfigPatches"`
		Containerd []string `yaml:"containerdConfigPatches"`
		Nodes      []struct {
			Role string `yaml:"role"`
		} `yaml:"nodes"`
	}
	render := func(t *testing.T, family IPFamily, port int) apiConfig {
		t.Helper()
		out, err := GenerateConfig(Config{Name: "rook", Workers: 2, IPFamily: family, APIServerPort: port})
		if err != nil {
			t.Fatalf("GenerateConfig(%q): %v", family, err)
		}
		var got apiConfig
		if err := yaml.Unmarshal(out, &got); err != nil {
			t.Fatalf("GenerateConfig(%q) rendered YAML that does not parse: %v\n%s", family, err, out)
		}
		if len(got.Nodes) != 3 {
			t.Fatalf("GenerateConfig(%q) rendered %d nodes, want 3:\n%s", family, len(got.Nodes), out)
		}
		return got
	}

	for _, family := range []IPFamily{IPv4, DualStack, DualStackIPv6} {
		t.Run(string(family), func(t *testing.T) {
			base := render(t, family, 0)
			got := render(t, family, 6443)
			if got.Networking == nil {
				t.Fatal("no networking block")
			}
			if got.Networking.APIServerAddress != "0.0.0.0" || got.Networking.APIServerPort != 6443 {
				t.Errorf("apiServerAddress/Port = %q/%d, want 0.0.0.0/6443",
					got.Networking.APIServerAddress, got.Networking.APIServerPort)
			}
			if base.Networking != nil {
				if got.Networking.IPFamily != base.Networking.IPFamily ||
					got.Networking.PodSubnet != base.Networking.PodSubnet ||
					got.Networking.ServiceSubnet != base.Networking.ServiceSubnet {
					t.Errorf("family keys changed: got %+v, want %+v", *got.Networking, *base.Networking)
				}
			}
			const sync = "[plugins.\"io.containerd.grpc.v1.cri\"]\n  image_pull_with_sync_fs = true"
			if len(got.Containerd) != 1 || !strings.Contains(got.Containerd[0], sync) {
				t.Errorf("containerd patches = %q, want the nodes to flush the images they pull", got.Containerd)
			}
			if len(got.Patches) != 1 {
				t.Fatalf("kubeadmConfigPatches has %d entries, want 1: %q", len(got.Patches), got.Patches)
			}
			var patch struct {
				Kind      string `yaml:"kind"`
				APIServer struct {
					CertSANs []string `yaml:"certSANs"`
				} `yaml:"apiServer"`
			}
			if err := yaml.Unmarshal([]byte(got.Patches[0]), &patch); err != nil {
				t.Fatalf("patch does not parse: %v\n%s", err, got.Patches[0])
			}
			if patch.Kind != "ClusterConfiguration" {
				t.Errorf("patch kind = %q, want ClusterConfiguration", patch.Kind)
			}
			if want := []string{"127.0.0.1", "localhost", "0.0.0.0"}; !slices.Equal(patch.APIServer.CertSANs, want) {
				t.Errorf("certSANs = %q, want %q", patch.APIServer.CertSANs, want)
			}
		})
	}
}

// The expected bytes were captured from GenerateConfig before APIServerPort
// existed.
func TestGenerateConfigDefaultUnchanged(t *testing.T) {
	const head = `kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
`
	const tail = `nodes:
- role: control-plane
- role: worker
- role: worker
`
	want := map[IPFamily]string{
		IPv4: head + tail,
		DualStack: head + `networking:
  ipFamily: dual
` + tail,
		DualStackIPv6: head + `networking:
  ipFamily: dual
  podSubnet: "fd00:10:244::/56,10.244.0.0/16"
  serviceSubnet: "fd00:10:96::/112,10.96.0.0/16"
` + tail,
	}
	for family, w := range want {
		out, err := GenerateConfig(Config{Name: "rook", Workers: 2, IPFamily: family, APIServerPort: 0})
		if err != nil {
			t.Fatalf("GenerateConfig(%q): %v", family, err)
		}
		if string(out) != w {
			t.Errorf("GenerateConfig(%q) changed:\n got:\n%s\nwant:\n%s", family, out, w)
		}
	}
}
