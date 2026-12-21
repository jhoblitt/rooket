package vm

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// goldenDomain is the fully populated definition testdata/domain.golden.xml
// renders.
func goldenDomain() Domain {
	const dir = "/home/user/.local/share/rooket/rook/vm/"
	return Domain{
		Cluster:       "rook",
		MemoryMiB:     16384,
		VCPUs:         8,
		RootDisk:      dir + "root.qcow2",
		DataDisk:      dir + "data.qcow2",
		ConsoleLog:    dir + "console.log",
		AuthorizedKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHJvb2tldC10ZXN0LWtleS1ub3QtYS1yZWFsLW9uZQ rooket-rook",
		Ports:         Ports{SSH: 2201, API: 26401, Registry: 5001},
	}
}

// parsedDomain is what the tests read back out of a rendered definition.
type parsedDomain struct {
	UUID    string   `xml:"uuid"`
	Entries []string `xml:"sysinfo>oemStrings>entry"`
	Disks   []struct {
		Source struct {
			File string `xml:"file,attr"`
		} `xml:"source"`
		Serial string `xml:"serial"`
	} `xml:"devices>disk"`
	Forwards []struct {
		Range struct {
			Start int `xml:"start,attr"`
			To    int `xml:"to,attr"`
		} `xml:"range"`
	} `xml:"devices>interface>portForward"`
}

func renderDomain(t *testing.T, d Domain) ([]byte, parsedDomain) {
	t.Helper()
	b, err := DomainXML(d)
	if err != nil {
		t.Fatalf("DomainXML: %v", err)
	}
	var p parsedDomain
	if err := xml.Unmarshal(b, &p); err != nil {
		t.Fatalf("the definition does not parse: %v\n%s", err, b)
	}
	return b, p
}

func TestDomainXMLGolden(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "domain.golden.xml"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := renderDomain(t, goldenDomain())
	if !bytes.Equal(got, want) {
		t.Errorf("DomainXML differs from testdata/domain.golden.xml\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// libvirt refuses to define a domain under a name it already holds with
// another UUID, so redefining a cluster depends on its UUID staying put.
func TestDomainXMLStableUUID(t *testing.T) {
	a := goldenDomain()
	_, first := renderDomain(t, a)

	a.MemoryMiB, a.VCPUs, a.Ports = 4096, 2, Ports{SSH: 2299}
	_, again := renderDomain(t, a)
	if first.UUID == "" || again.UUID != first.UUID {
		t.Errorf("the same cluster got UUIDs %q and %q, want one non-empty UUID", first.UUID, again.UUID)
	}

	b := goldenDomain()
	b.Cluster = "other"
	_, other := renderDomain(t, b)
	if other.UUID == first.UUID {
		t.Errorf("clusters %q and %q share UUID %q", a.Cluster, b.Cluster, first.UUID)
	}
}

func TestDomainXMLEscapes(t *testing.T) {
	d := goldenDomain()
	d.AuthorizedKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHJvb2tldA a<&>b"
	d.RootDisk = "/home/o'brien & co/root.qcow2"

	b, p := renderDomain(t, d)
	if !bytes.Contains(b, []byte("a&lt;&amp;&gt;b")) || bytes.Contains(b, []byte("a<&>b")) {
		t.Errorf("the key comment is not escaped:\n%s", b)
	}
	if want := []string{"io.systemd.credential:ssh.authorized_keys.root=" + d.AuthorizedKey, hostKeyCredential()}; !slices.Equal(p.Entries, want) {
		t.Errorf("OEM strings = %q, want %q", p.Entries, want)
	}
	if len(p.Disks) == 0 || p.Disks[0].Source.File != d.RootDisk {
		t.Errorf("root disk reads back as %+v, want %q", p.Disks, d.RootDisk)
	}
}

func TestDomainXMLOmitsZeroForwardsAndDataDisk(t *testing.T) {
	d := goldenDomain()
	d.Ports = Ports{SSH: 2201}
	d.DataDisk = ""

	_, p := renderDomain(t, d)
	if len(p.Forwards) != 1 || p.Forwards[0].Range.Start != 2201 || p.Forwards[0].Range.To != 22 {
		t.Errorf("port forwards = %+v, want only 2201 to 22", p.Forwards)
	}
	if len(p.Disks) != 1 || p.Disks[0].Source.File != d.RootDisk {
		t.Errorf("disks = %+v, want only the root disk", p.Disks)
	}
}

func TestDomainXMLRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Domain)
		want   string
	}{
		{"no cluster", func(d *Domain) { d.Cluster = "" }, "no cluster name"},
		{"no memory", func(d *Domain) { d.MemoryMiB = 0 }, "memory"},
		{"no vCPUs", func(d *Domain) { d.VCPUs = 0 }, "vCPU"},
		{"relative root disk", func(d *Domain) { d.RootDisk = "root.qcow2" }, "root.qcow2"},
		{"relative data disk", func(d *Domain) { d.DataDisk = "data.qcow2" }, "data.qcow2"},
		{"relative console log", func(d *Domain) { d.ConsoleLog = "console.log" }, "console.log"},
		{"no key", func(d *Domain) { d.AuthorizedKey = "" }, "key"},
		{"two keys", func(d *Domain) { d.AuthorizedKey = "ssh-ed25519 AAAA a\nssh-ed25519 BBBB b" }, "key"},
		{"port out of range", func(d *Domain) { d.Ports.API = 65536 }, "65536"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := goldenDomain()
			tc.mutate(&d)
			b, err := DomainXML(d)
			if err == nil {
				t.Fatalf("DomainXML accepted it:\n%s", b)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}
}
