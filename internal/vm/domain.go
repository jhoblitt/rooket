// Package vm owns the rootless libvirt VM a VM-mode cluster runs in.
package vm

import (
	"bytes"
	"crypto/sha1"
	"encoding/xml"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
)

const (
	// URI is the libvirt connection every VM lives on: the user's session,
	// which needs no root.
	URI = "qemu:///session"
	// MarkerNS is the namespace of the metadata element that marks a domain
	// as rooket's.
	MarkerNS = "https://github.com/jhoblitt/rooket"
	// GuestAPIPort is the port the API server listens on inside the guest.
	GuestAPIPort = 6443
	// DataDiskSerial is the serial the guest finds its data disk by.
	DataDiskSerial = "rooketdata"
)

// Ports are the host loopback ports forwarded into the guest.
type Ports struct{ SSH, API, Registry int }

// Domain is what DomainXML needs to define one cluster's VM.
type Domain struct {
	Cluster       string // the rooket cluster name; the domain is DomainName(Cluster)
	MemoryMiB     int
	VCPUs         int
	RootDisk      string // absolute path, qcow2
	DataDisk      string // absolute path, qcow2; "" for a VM with no data disk
	ConsoleLog    string // absolute path the serial console is written to
	AuthorizedKey string // one line, as in authorized_keys
	Ports         Ports  // a zero port gets no forward
}

// DomainName is the libvirt domain name of a cluster's VM.
func DomainName(cluster string) string { return "rooket-" + cluster }

// domainView holds a Domain's values as they appear in the definition: every
// string already XML-escaped, so the template has nothing left to escape.
type domainView struct {
	Name, UUID, MarkerNS, Cluster      string
	MemoryMiB, VCPUs                   int
	AuthorizedKey, HostKeyCredential   string
	RootDisk, DataDisk, DataDiskSerial string
	ConsoleLog                         string
	Forwards                           []forward
}

type forward struct{ Host, Guest int }

var domainTmpl = template.Must(template.New("domain").Parse(`<domain type='kvm'>
  <name>{{.Name}}</name>
  <uuid>{{.UUID}}</uuid>
  <metadata>
    <rooket:cluster xmlns:rooket='{{.MarkerNS}}'>{{.Cluster}}</rooket:cluster>
  </metadata>
  <memory unit='MiB'>{{.MemoryMiB}}</memory>
  <vcpu>{{.VCPUs}}</vcpu>
  <os>
    <type arch='x86_64'>hvm</type>
    <boot dev='hd'/>
    <smbios mode='sysinfo'/>
  </os>
  <sysinfo type='smbios'>
    <oemStrings>
      <entry>io.systemd.credential:ssh.authorized_keys.root={{.AuthorizedKey}}</entry>
      <entry>{{.HostKeyCredential}}</entry>
    </oemStrings>
  </sysinfo>
  <features><acpi/><apic/></features>
  <cpu mode='host-passthrough'/>
  <clock offset='utc'/>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='{{.RootDisk}}'/>
      <target dev='vda' bus='virtio'/>
    </disk>
{{- if .DataDisk}}
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='{{.DataDisk}}'/>
      <target dev='vdb' bus='virtio'/>
      <serial>{{.DataDiskSerial}}</serial>
    </disk>
{{- end}}
    <interface type='user'>
      <backend type='passt'/>
      <model type='virtio'/>
{{- range .Forwards}}
      <portForward proto='tcp' address='127.0.0.1'><range start='{{.Host}}' to='{{.Guest}}'/></portForward>
{{- end}}
    </interface>
    <serial type='file'><source path='{{.ConsoleLog}}'/><target port='0'/></serial>
    <console type='file'><source path='{{.ConsoleLog}}'/><target type='serial' port='0'/></console>
    <rng model='virtio'><backend model='random'>/dev/urandom</backend></rng>
    <memballoon model='virtio' freePageReporting='on'/>
  </devices>
</domain>
`))

// DomainXML renders the libvirt definition of d's VM.
func DomainXML(d Domain) ([]byte, error) {
	if err := d.validate(); err != nil {
		return nil, fmt.Errorf("defining %s: %w", DomainName(d.Cluster), err)
	}
	v := domainView{
		Name:              escape(DomainName(d.Cluster)),
		UUID:              domainUUID(d.Cluster),
		MarkerNS:          escape(MarkerNS),
		Cluster:           escape(d.Cluster),
		MemoryMiB:         d.MemoryMiB,
		VCPUs:             d.VCPUs,
		AuthorizedKey:     escape(d.AuthorizedKey),
		HostKeyCredential: escape(hostKeyCredential()),
		RootDisk:          escape(d.RootDisk),
		DataDisk:          escape(d.DataDisk),
		DataDiskSerial:    escape(DataDiskSerial),
		ConsoleLog:        escape(d.ConsoleLog),
	}
	for _, f := range []forward{{d.Ports.SSH, 22}, {d.Ports.API, GuestAPIPort}, {d.Ports.Registry, d.Ports.Registry}} {
		if f.Host != 0 {
			v.Forwards = append(v.Forwards, f)
		}
	}
	var b bytes.Buffer
	if err := domainTmpl.Execute(&b, v); err != nil {
		return nil, fmt.Errorf("rendering the definition of %s: %w", DomainName(d.Cluster), err)
	}
	return b.Bytes(), nil
}

func (d Domain) validate() error {
	var errs []error
	if d.Cluster == "" {
		errs = append(errs, errors.New("no cluster name"))
	}
	if d.MemoryMiB <= 0 {
		errs = append(errs, fmt.Errorf("memory %d MiB is not positive", d.MemoryMiB))
	}
	if d.VCPUs <= 0 {
		errs = append(errs, fmt.Errorf("%d vCPUs is not positive", d.VCPUs))
	}
	paths := [][2]string{{"root disk", d.RootDisk}, {"console log", d.ConsoleLog}}
	if d.DataDisk != "" {
		paths = append(paths, [2]string{"data disk", d.DataDisk})
	}
	for _, p := range paths {
		if !filepath.IsAbs(p[1]) {
			errs = append(errs, fmt.Errorf("%s path %q is not absolute", p[0], p[1]))
		}
	}
	if d.AuthorizedKey == "" || strings.ContainsAny(d.AuthorizedKey, "\r\n") {
		errs = append(errs, fmt.Errorf("authorized key %q is not one line", d.AuthorizedKey))
	}
	for _, p := range []int{d.Ports.SSH, d.Ports.API, d.Ports.Registry} {
		if p < 0 || p > 65535 {
			errs = append(errs, fmt.Errorf("port %d is out of range", p))
		}
	}
	return errors.Join(errs...)
}

func escape(s string) string {
	var b strings.Builder
	// EscapeText escapes both quote characters, so its output is safe inside
	// an attribute as well as in element text.
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// uuidNamespaceURL is RFC 9562's namespace for names that are URLs.
var uuidNamespaceURL = [16]byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}

// domainUUID is the name-based (version 5) UUID of the URL MarkerNS/cluster.
// libvirt refuses to define a name it already holds under a different UUID,
// so a UUID drawn from the cluster name alone is what lets a cluster's
// domain be defined again in place.
func domainUUID(cluster string) string {
	u := sha1.Sum(slices.Concat(uuidNamespaceURL[:], []byte(MarkerNS+"/"+cluster)))
	u[6] = u[6]&0x0f | 0x50
	u[8] = u[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}
