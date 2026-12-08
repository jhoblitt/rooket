package cluster

import (
	"net/netip"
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
