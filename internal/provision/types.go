// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// VM represents a Cloud.ru virtual machine.
type VM struct {
	// CreationDescription is read for reconciliation only. It can contain
	// arbitrary text written by another caller and is never exported.
	CreationDescription string `json:"-"`
	ID                  string `json:"id"`
	ProjectID           string `json:"project_id,omitempty"`
	Name                string `json:"name"`
	Status              string `json:"state"` // running, stopped, error, creating
	FlavorID            string `json:"flavor_id"`
	// FlavorName is the name of the flavor the list gives with its id
	// (flavor{id,name}).
	FlavorName string `json:"-"`
	ImageID    string `json:"image_id"`
	Region     string `json:"availability_zone_id"`
	PublicIP   string `json:"public_ip,omitempty"`
	FloatingIP string `json:"floating_ip,omitempty"`
	// InterfaceIDs holds network interface IDs listed on the VM (interfaces[].id).
	InterfaceIDs []string `json:"-"`
	// InterfaceFloatingIPs holds all floating IPs listed on the VM's interfaces
	// (interfaces[].floating_ip) in response order.
	InterfaceFloatingIPs []IfaceFloatingIP `json:"-"`
	// DirectIPs holds addresses from direct_ip interfaces in response order.
	DirectIPs []string  `json:"-"`
	CreatedAt time.Time `json:"created_time"`
	// The /api/v1/vms list returns the zone nested, not as a flat id.
	AvailabilityZone *ZoneRef `json:"availability_zone,omitempty"`
}

// UnmarshalJSON also reads the documented nested fields of GET /api/v1/vms
// (openapi-v3): flavor{id}, image{id} and the public address on the
// interfaces — interfaces[].floating_ip.ip_address, or ip_address of a
// direct_ip interface. The flat flavor_id/image_id/public_ip/floating_ip are
// not in the spec and came back empty (BACKLOG [04], api-contract §4.4);
// they are kept for answers that still carry them.
func (v *VM) UnmarshalJSON(b []byte) error {
	type plain VM
	var r struct {
		plain
		Flavor     *ZoneRef      `json:"flavor"`
		Image      *ZoneRef      `json:"image"`
		Interfaces []VMInterface `json:"interfaces"`
		// Shadows plain.CreatedAt: a time without a zone ("…T20:48:44.123")
		// must not make the whole VM — and its state — unreadable.
		CreatedTime string `json:"created_time"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*v = VM(r.plain)
	v.CreationDescription = r.Description
	v.CreatedAt = parseAPITime(r.CreatedTime)
	if v.FlavorID == "" && r.Flavor != nil {
		v.FlavorID = r.Flavor.ID
	}
	if r.Flavor != nil && r.Flavor.ID == v.FlavorID {
		v.FlavorName = r.Flavor.Name
	}
	if v.ImageID == "" && r.Image != nil {
		v.ImageID = r.Image.ID
	}
	for _, in := range r.Interfaces {
		if id := strings.TrimSpace(in.ID); id != "" && !slices.Contains(v.InterfaceIDs, id) {
			v.InterfaceIDs = append(v.InterfaceIDs, id)
		}
		if in.FloatingIP != nil && !in.HasConflictingFloatingIPIDs() {
			fip := IfaceFloatingIP{
				ID:        in.ResolvedFloatingIPID(),
				Name:      strings.TrimSpace(in.FloatingIP.Name),
				IPAddress: strings.TrimSpace(in.FloatingIP.IPAddress),
				State:     strings.TrimSpace(in.FloatingIP.State),
			}
			if fip.ID != "" || fip.IPAddress != "" {
				v.InterfaceFloatingIPs = append(v.InterfaceFloatingIPs, fip)
			}
			if strings.TrimSpace(v.FloatingIP) == "" && fip.IPAddress != "" {
				v.FloatingIP = fip.IPAddress
			}
		}
		if in.Type == "direct_ip" {
			if ip := strings.TrimSpace(in.IPAddress); ip != "" {
				v.DirectIPs = append(v.DirectIPs, ip)
				if strings.TrimSpace(v.PublicIP) == "" {
					v.PublicIP = ip
				}
			}
		}
	}
	return nil
}

// parseAPITime reads the API's timestamps: RFC 3339 with or without
// fractions, or without a zone (taken as UTC). Anything else is zero.
func parseAPITime(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// ZoneRef is a nested {id,name} availability-zone reference.
type ZoneRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ZoneID returns the VM's availability-zone id from either the flat or nested field.
func (v *VM) ZoneID() string {
	if v.Region != "" {
		return v.Region
	}
	if v.AvailabilityZone != nil {
		return v.AvailabilityZone.ID
	}
	return ""
}

// MatchesProject reports whether the VM's explicitly reported project_id (if
// any) matches projectID. When v.ProjectID is empty after trimming whitespace,
// it returns true so mocks and responses that omit project_id keep working.
func (v *VM) MatchesProject(projectID string) bool {
	if v == nil {
		return false
	}
	got := strings.TrimSpace(v.ProjectID)
	if got == "" {
		return true
	}
	want := strings.TrimSpace(projectID)
	if want == "" {
		return false
	}
	return projectscope.Canonical(got) == projectscope.Canonical(want)
}

// CreateVMRequest contains parameters for VM creation (v1.1 schema).
//
// The field set mirrors the request body proven to work against the Cloud.ru
// tenant by the Python reference implementation: it prefers *_name fields
// (flavor_name, image_name, disk_type_name) over UUIDs, carries an explicit
// interfaces section (subnet + security groups + optional attach_external_ip_id
// for "variant A" floating-IP attach at creation), and omits empty public_key
// (an empty string triggers a 500 on this platform).
type CreateVMRequest struct {
	Description        string            `json:"description,omitempty"`
	ProjectID          string            `json:"project_id"`
	Name               string            `json:"name"`
	FlavorID           string            `json:"flavor_id,omitempty"`
	FlavorName         string            `json:"flavor_name,omitempty"`
	ImageID            string            `json:"image_id,omitempty"`
	ImageName          string            `json:"image_name,omitempty"`
	AvailabilityZoneID string            `json:"availability_zone_id,omitempty"`
	Disks              []DiskReq         `json:"disks"`
	ImageMetadata      map[string]string `json:"image_metadata,omitempty"`
	Interfaces         []InterfaceReq    `json:"interfaces,omitempty"`
	// SecretMetadata: ImageMetadata carries a value that may be a secret —
	// a password, evo's or the caller's, or any value the caller gave —
	// not only evo's public key, login and hostname (images.SendsSecret).
	// CreateVM marks the call so (secretsent). Never sent.
	SecretMetadata bool `json:"-"`
}

// DiskReq describes a disk to attach to a new VM (VmCreateNewDiskItem).
// Either DiskTypeID or DiskTypeName may be set; name is preferred to avoid
// pinning to a UUID that can change between projects/images.
type DiskReq struct {
	Name         string `json:"name"`
	Size         int    `json:"size"`
	DiskTypeID   string `json:"disk_type_id,omitempty"`
	DiskTypeName string `json:"disk_type_name,omitempty"`
}

// InterfaceReq describes a network interface for VM creation (v1.1).
// AttachExternalIPID, when set, attaches an existing available floating IP at
// creation time ("variant A"). new_external_ip is intentionally never sent: it
// triggers 500 ExternalNetNotFound on this platform.
type InterfaceReq struct {
	Type                     string   `json:"type"` // "regular" | "direct_ip"
	SubnetID                 string   `json:"subnet_id,omitempty"`
	InterfaceSecurityEnabled bool     `json:"interface_security_enabled"`
	SecurityGroups           []string `json:"security_groups,omitempty"`
	AttachExternalIPID       string   `json:"attach_external_ip_id,omitempty"`
}

// Subnet represents a Cloud.ru subnet (GET /api/v1/subnets).
type Subnet struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	AvailabilityZoneID string `json:"availability_zone_id"`
	// AvailabilityZoneName is the name of the zone the answer gives with
	// its id (availability_zone{id,name}): a person reads the zone by it.
	AvailabilityZoneName string `json:"-"`
	SubnetAddress        string `json:"subnet_address,omitempty"`
	VPCID                string `json:"vpc_id,omitempty"`
	// Default: the zone's main subnet (PublicSubnetListItemResponse.default).
	Default bool `json:"default,omitempty"`
	// RoutedNetwork: a routed subnet; a floating IP binds only to an
	// interface in one (docs, «Публичные IP-адреса», ограничения).
	RoutedNetwork bool `json:"routed_network,omitempty"`
	// DefaultGateway: DHCP answers from it (udp 67), so a closed egress
	// must still allow it.
	DefaultGateway string `json:"default_gateway,omitempty"`
	// DNSServers is nil when the answer has no dns_servers field, empty
	// when the subnet has none: then a VM resolves no names (docs,
	// troubleshooting «Temporary failure in name resolution»).
	DNSServers *[]any `json:"dns_servers,omitempty"`
	State      string `json:"state,omitempty"` // created, error, creating…
	Type       string `json:"type,omitempty"`  // regular, vpc, technical, zone_technical
}

// NoDNS reports a subnet the API lists with an empty dns_servers.
func (s *Subnet) NoDNS() bool {
	return s != nil && s.DNSServers != nil && len(*s.DNSServers) == 0
}

// UnmarshalJSON reads the zone from the documented nested
// availability_zone{id,name}: the flat availability_zone_id is not in the
// spec and was always empty, so subnets were matched to zones by name only
// (api-contract §4.3).
func (s *Subnet) UnmarshalJSON(b []byte) error {
	type plain Subnet
	var r struct {
		plain
		AvailabilityZone *ZoneRef `json:"availability_zone"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*s = Subnet(r.plain)
	if s.AvailabilityZoneID == "" && r.AvailabilityZone != nil {
		s.AvailabilityZoneID = r.AvailabilityZone.ID
	}
	if s.AvailabilityZoneName == "" && r.AvailabilityZone != nil && r.AvailabilityZone.ID == s.AvailabilityZoneID {
		s.AvailabilityZoneName = r.AvailabilityZone.Name
	}
	return nil
}

// SecurityGroup represents a Cloud.ru security group (GET /api/v1/security-groups).
// The documented list response has no rules, only their counts: read them
// with ListSecurityGroupRules.
type SecurityGroup struct {
	// Only the complete cleanup inventory checks an explicitly returned scope.
	projectID          json.RawMessage
	ID                 string `json:"id"`
	Name               string `json:"name"`
	AvailabilityZoneID string `json:"availability_zone_id,omitempty"`
	// AvailabilityZoneName: as Subnet's (P-N1: a group's zone is
	// {id, name, enabled}).
	AvailabilityZoneName string `json:"-"`
	// Default: the zone's default group (API field "default").
	Default bool `json:"default,omitempty"`
	// HasInterfaces: the API says interfaces are in the group
	// (has_interfaces); how many, the list of interfaces tells.
	HasInterfaces bool     `json:"has_interfaces,omitempty"`
	Rules         []SGRule `json:"rules,omitempty"`
}

// Interface is a network interface of the project
// (GET /api/v1/interfaces): attached to a VM or free, with its addressing,
// subnet, floating IP, security groups, and allowed address pairs.
type Interface struct {
	ID           string       `json:"id"`
	Name         string       `json:"name,omitempty"`
	Description  string       `json:"description,omitempty"`
	IPAddress    string       `json:"ip_address,omitempty"`
	State        string       `json:"state,omitempty"`
	Type         string       `json:"type,omitempty"`
	Primary      *bool        `json:"primary,omitempty"`
	CreatedTime  string       `json:"created_time,omitempty"`
	ModifiedTime string       `json:"modified_time,omitempty"`
	VM           *InterfaceVM `json:"vm,omitempty"`
	// VMUnknown is true when the JSON payload omitted the "vm" field entirely,
	// distinct from an explicit "vm": null which confirms an unattached (free)
	// interface.
	VMUnknown           bool             `json:"-"`
	FloatingIP          *IfaceFloatingIP `json:"floating_ip,omitempty"`
	SecurityGroups      []InterfaceGroup `json:"security_groups,omitempty"`
	Subnet              *InterfaceSubnet `json:"subnet,omitempty"`
	AllowedAddressPairs []AddressPair    `json:"allowed_address_pairs,omitempty"`
}

// UnmarshalJSON decodes an interface item. Nested references must be null or
// valid objects (except subnet, which older fixtures may encode as a valid CIDR
// string); id and non-null vm.id, subnet.id and floating_ip.id must be valid
// UUIDs, omitted vm is tracked as VMUnknown (distinct from explicit vm: null),
// security_groups must be an explicit JSON array of complete objects (UUID id,
// non-empty name and state), and any allowed_address_pairs entries must be
// valid objects with a valid IP/CIDR ip_address and non-empty mac_address so
// incomplete or corrupt API responses are never mistaken for free interfaces,
// absent subnet/floating_ip references, empty groups, or incomplete address
// pairs.
func (in *Interface) UnmarshalJSON(b []byte) error {
	type plain Interface
	var raw struct {
		plain
		Subnet              json.RawMessage `json:"subnet"`
		VM                  json.RawMessage `json:"vm"`
		FloatingIP          json.RawMessage `json:"floating_ip"`
		SecurityGroups      json.RawMessage `json:"security_groups"`
		AllowedAddressPairs json.RawMessage `json:"allowed_address_pairs"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*in = Interface(raw.plain)
	in.ID = strings.TrimSpace(in.ID)
	if !isUUID(in.ID) {
		return fmt.Errorf("%s", i18n.T("interface has invalid id", "у интерфейса некорректный id"))
	}
	var err error
	if in.Subnet, err = decodeInterfaceSubnet(raw.Subnet); err != nil {
		return err
	}
	trimmedVM := bytes.TrimSpace(raw.VM)
	if len(trimmedVM) == 0 {
		in.VM = nil
		in.VMUnknown = true
	} else {
		in.VMUnknown = false
		if in.VM, err = decodeNestedObject[InterfaceVM](trimmedVM); err != nil {
			return err
		}
		if in.VM != nil {
			in.VM.ID = strings.TrimSpace(in.VM.ID)
			if !isUUID(in.VM.ID) {
				return fmt.Errorf("%s", i18n.T("interface vm has invalid id", "в объекте ВМ интерфейса некорректный id"))
			}
		}
	}
	if in.FloatingIP, err = decodeNestedObject[IfaceFloatingIP](raw.FloatingIP); err != nil {
		return err
	}
	if in.FloatingIP != nil {
		in.FloatingIP.ID = strings.TrimSpace(in.FloatingIP.ID)
		if !isUUID(in.FloatingIP.ID) {
			return fmt.Errorf("%s", i18n.T("interface floating_ip has invalid id", "в объекте floating_ip интерфейса некорректный id"))
		}
	}
	if in.SecurityGroups, err = decodeRequiredObjectArray[InterfaceGroup](raw.SecurityGroups, "security_groups"); err != nil {
		return err
	}
	for i := range in.SecurityGroups {
		in.SecurityGroups[i].ID = strings.TrimSpace(in.SecurityGroups[i].ID)
		if !isUUID(in.SecurityGroups[i].ID) {
			return fmt.Errorf("%s", i18n.T("interface security_groups entry has invalid id", "в элементе security_groups интерфейса некорректный id"))
		}
		if strings.TrimSpace(in.SecurityGroups[i].Name) == "" || strings.TrimSpace(in.SecurityGroups[i].State) == "" {
			return fmt.Errorf("%s", i18n.T("interface security_groups entry missing name or state", "в элементе security_groups интерфейса отсутствует name или state"))
		}
	}
	if in.AllowedAddressPairs, err = decodeOptionalObjectArray[AddressPair](raw.AllowedAddressPairs, "allowed_address_pairs"); err != nil {
		return err
	}
	for i := range in.AllowedAddressPairs {
		in.AllowedAddressPairs[i].IPAddress = strings.TrimSpace(in.AllowedAddressPairs[i].IPAddress)
		in.AllowedAddressPairs[i].MACAddress = strings.TrimSpace(in.AllowedAddressPairs[i].MACAddress)
		if !validIPOrCIDR(in.AllowedAddressPairs[i].IPAddress) {
			return fmt.Errorf("%s", i18n.T("interface allowed_address_pairs entry has invalid ip_address", "в элементе allowed_address_pairs интерфейса некорректный ip_address"))
		}
		if in.AllowedAddressPairs[i].MACAddress == "" {
			return fmt.Errorf("%s", i18n.T("interface allowed_address_pairs entry missing mac_address", "в элементе allowed_address_pairs интерфейса отсутствует mac_address"))
		}
	}
	return nil
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func validIPOrCIDR(s string) bool {
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Zone() == ""
	}
	if _, err := netip.ParsePrefix(s); err == nil {
		return true
	}
	return false
}

func decodeRequiredObjectArray[T any](raw json.RawMessage, field string) ([]T, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%s", i18n.Tf("interface missing %s array", "в ответе интерфейса отсутствует массив %s", field))
	}
	return decodeObjectArray[T](trimmed, field)
}

func decodeOptionalObjectArray[T any](raw json.RawMessage, field string) ([]T, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	return decodeObjectArray[T](trimmed, field)
}

func decodeObjectArray[T any](trimmed []byte, field string) ([]T, error) {
	if trimmed[0] != '[' {
		return nil, fmt.Errorf("%s", i18n.Tf("interface %s is not an array", "поле %s интерфейса не является массивом", field))
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(trimmed, &elems); err != nil {
		return nil, err
	}
	out := make([]T, 0, len(elems))
	for _, el := range elems {
		item := bytes.TrimSpace(el)
		if len(item) == 0 || item[0] != '{' {
			return nil, fmt.Errorf("%s", i18n.Tf("interface %s entry is not an object", "элемент %s интерфейса не является объектом", field))
		}
		var v T
		if err := json.Unmarshal(item, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func decodeInterfaceSubnet(raw json.RawMessage) (*InterfaceSubnet, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var cidr string
		if err := json.Unmarshal(trimmed, &cidr); err != nil {
			return nil, err
		}
		if _, err := netip.ParsePrefix(strings.TrimSpace(cidr)); err != nil {
			return nil, fmt.Errorf("%s", i18n.T("interface subnet string is not a valid CIDR", "строковое поле subnet интерфейса не является корректным CIDR"))
		}
		return nil, nil
	}
	sub, err := decodeNestedObject[InterfaceSubnet](trimmed)
	if err != nil {
		return nil, err
	}
	if sub != nil {
		sub.ID = strings.TrimSpace(sub.ID)
		if !isUUID(sub.ID) {
			return nil, fmt.Errorf("%s", i18n.T("interface subnet has invalid id", "в объекте подсети интерфейса некорректный id"))
		}
	}
	return sub, nil
}

func decodeNestedObject[T any](raw json.RawMessage) (*T, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var out T
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AddressPair is an allowed address pair of an interface
// (AllowedAddressPairMiniResponse).
type AddressPair struct {
	IPAddress  string `json:"ip_address"`
	MACAddress string `json:"mac_address"`
}

// InterfaceGroup is a security group of an interface, as the list names it.
type InterfaceGroup struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	State string `json:"state,omitempty"`
}

// InterfaceSubnet is the subnet of an interface, as the list names it
// (SubnetWithAddressMiniResponse).
type InterfaceSubnet struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	State         string `json:"state,omitempty"`
	Address       string `json:"subnet_address,omitempty"`
	RoutedNetwork *bool  `json:"routed_network,omitempty"`
}

// InterfaceVM is the VM of an interface, as the list names it.
type InterfaceVM struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	State string `json:"state,omitempty"`
}

// UnmarshalJSON reads the zone from the nested availability_zone{id}, as
// for Subnet.
func (g *SecurityGroup) UnmarshalJSON(b []byte) error {
	type plain SecurityGroup
	var r struct {
		plain
		AvailabilityZone *ZoneRef        `json:"availability_zone"`
		ProjectID        json.RawMessage `json:"project_id"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*g = SecurityGroup(r.plain)
	g.projectID = r.ProjectID
	if g.AvailabilityZoneID == "" && r.AvailabilityZone != nil {
		g.AvailabilityZoneID = r.AvailabilityZone.ID
	}
	if g.AvailabilityZoneName == "" && r.AvailabilityZone != nil && r.AvailabilityZone.ID == g.AvailabilityZoneID {
		g.AvailabilityZoneName = r.AvailabilityZone.Name
	}
	return nil
}

// SGRule is a security-group rule. Used both for reading existing rules and for
// creating new ones (POST /api/v1/security-groups/{id}/rules). The create
// endpoint requires direction/ether_type/ip_protocol/port_range and rejects
// unknown fields (additionalProperties:false), so id/description/remote/state
// are omitempty.
type SGRule struct {
	ID             string `json:"id,omitempty"`
	Direction      string `json:"direction"`   // ingress | egress
	EtherType      string `json:"ether_type"`  // IPv4 | IPv6
	IPProtocol     string `json:"ip_protocol"` // tcp | udp | icmp
	PortRange      string `json:"port_range"`  // e.g. "80:80"
	RemoteIPPrefix string `json:"remote_ip_prefix,omitempty"`
	Description    string `json:"description,omitempty"`
	State          string `json:"state,omitempty"` // read only: created, creating, deleting, error…
	// RemoteSecurityGroup is the group the rule lets in, when its source
	// is a group and not a prefix (read only: the answer's
	// remote_security_group; a request names the group by another field).
	// Such a rule lets in the interfaces of that group, not any address.
	RemoteSecurityGroup *SGRuleGroup `json:"remote_security_group,omitempty"`
	// RemoteSecurityGroupID names the source group in a request (write
	// only: the answer names it in RemoteSecurityGroup).
	RemoteSecurityGroupID string `json:"remote_security_group_id,omitempty"`
}

// SGRuleGroup is the source group of a rule, as the API names it.
type SGRuleGroup struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// DiskType represents a Cloud.ru disk type (GET /api/v1/disk-types).
type DiskType struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// The limits, the zones and the speed of the type
	// (PublicDiskTypeResponse); nil when the answer does not name them.
	MinSize     *int            `json:"min_size,omitempty"`
	MaxSize     *int            `json:"max_size,omitempty"`
	FreeTier    *bool           `json:"free_tier,omitempty"`
	Zones       []DiskTypeZone  `json:"availability_zones,omitempty"`
	SpeedLimits []DiskTypeSpeed `json:"speed_limits,omitempty"`
}

// DiskTypeZone is a zone of a disk type
// (PublicAvailabilityZoneDiskTypeResponse).
type DiskTypeZone struct {
	ID      string `json:"availability_zone_id"`
	Name    string `json:"availability_zone_name"`
	Enabled bool   `json:"enabled"`
}

// DiskTypeSpeed is a speed limit of a disk type by the disk's size
// (SpeedLimit): the units are the specification's, as given.
type DiskTypeSpeed struct {
	Size      int `json:"size"`
	LimitBW   int `json:"limit_bw"`
	LimitRate int `json:"limit_rate"`
}

// ZoneNames are the zones a disk of the type can be created in: the
// enabled ones; empty when it names zones and none is, nil when the answer
// names no zones.
func (d *DiskType) ZoneNames() []string {
	if d.Zones == nil {
		return nil
	}
	out := []string{}
	for _, z := range d.Zones {
		if z.Enabled {
			out = append(out, z.Name)
		}
	}
	return out
}

// AvailabilityZone represents a Cloud.ru availability zone.
type AvailabilityZone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Enabled false: the zone takes no new resources (Closed). Nil when
	// the answer has no field.
	Enabled *bool `json:"enabled,omitempty"`
	// Default: the zone the console offers first.
	Default bool `json:"default,omitempty"`
}

// Flavor represents a VM sizing tier.
type Flavor struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	VCPUs    int    `json:"cpu"`
	RAMGB    int    `json:"ram"`
	DiskGB   int    `json:"disk_gb,omitempty"`
	FreeTier bool   `json:"free_tier"`
	// GPU, Share and the rest are what FlavorSchema says beyond the size
	// (release plan 1.5, С5; FB15-1, FB15-3): the guaranteed share of a
	// vCPU as the API writes it ("1:10" — 10 % of a core), the GPUs, the
	// type (spot), the zones. Empty when the answer does not carry them:
	// evo claims nothing it was not told.
	GPU   *int         `json:"gpu,omitempty"`
	Share string       `json:"oversubscription,omitempty"`
	Type  *FlavorType  `json:"flavor_type,omitempty"`
	Zones []FlavorZone `json:"availability_zones,omitempty"`
}

// FlavorType is the part of FlavorTypeSchema evo reads.
type FlavorType struct {
	IsSpot bool `json:"is_spot"`
}

// FlavorZone is a zone of a flavor (AvailabilityZoneFlavorSchema).
type FlavorZone struct {
	ID      string `json:"availability_zone_id"`
	Name    string `json:"availability_zone_name"`
	Enabled bool   `json:"enabled"`
	// Available is the zone's «available» when the answer has it: the
	// specification makes it required, the platform sends none (CMP-25,
	// api-probe 28 and 29, 2 of 2). nil is not «unavailable».
	Available *bool `json:"available,omitempty"`
	// State is the zone's FlavorState: created, creating, deleting,
	// error_creating, error_deleting (the specification); "" when not sent.
	State string `json:"state,omitempty"`
}

// Spot reports whether the flavor's type makes interruptible VMs.
func (f *Flavor) Spot() bool { return f.Type != nil && f.Type.IsSpot }

// ZoneNames are the zones a VM of the flavor can be created in: enabled,
// not marked unavailable (the platform sends no «available», CMP-25), and
// created — a flavor still being created or deleted in a zone, or failed
// there, is not one to promise (the values the platform sends are not
// probed yet: the specification's FlavorState). Empty when it names zones
// and none is, nil when the answer names no zones.
func (f *Flavor) ZoneNames() []string {
	if f.Zones == nil {
		return nil
	}
	out := []string{}
	for _, z := range f.Zones {
		if z.Enabled && (z.Available == nil || *z.Available) && (z.State == "" || z.State == "created") {
			out = append(out, z.Name)
		}
	}
	return out
}

// Image types of the catalogue (GET /api/v1/images?type=…).
const (
	ImageTypePublic      = "public"
	ImageTypeMarketplace = "marketplace"
	ImageTypePrivate     = "private"
)

// Image represents a Cloud.ru VM boot image (PublicImageResponse of the
// compute spec, without the icon, the cloud-init template and the fields:
// those come from GetImage).
type Image struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	// Type is public, marketplace or private (an image of a project).
	Type      string `json:"type,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	Public    bool   `json:"public,omitempty"`
	// MinCPU is in vCPU, MinRAM and MinDisk in GB.
	MinCPU      int    `json:"min_cpu,omitempty"`
	MinRAM      int    `json:"min_ram,omitempty"`
	MinDisk     int    `json:"min_disk,omitempty"`
	CreatedTime string `json:"created_time,omitempty"`
	OS          string `json:"os"`     // not in the spec; usually empty
	Status      string `json:"status"` // not in the spec; usually empty
	// AvailZones is the documented build state per zone
	// (availability_zones[].state, .enabled; api-contract §4.6).
	AvailZones []ImageAvailZone `json:"availability_zones,omitempty"`
	// NotInProject marks a shared image that the project's own view of the
	// catalogue (GET /images?project_id=) leaves out: creating a VM from it
	// fails with 422 wrong_image (seen live 16.10.2026). images.Catalog sets
	// it; the API never sends it.
	NotInProject bool `json:"-"`
}

// ImageFilter is the server-side query of GET /api/v1/images. Name and
// DisplayName match a substring, case-insensitive (checked live 16.10.2026).
// Zero fields are not sent.
type ImageFilter struct {
	Name        string
	DisplayName string
	// Type is public, marketplace or private.
	Type               string
	Enabled            *bool
	NeedGPU            *bool
	AvailabilityZoneID string
	// ProjectID asks for the catalogue as this project sees it: the shared
	// images the project can use plus its own. It combines with the other
	// fields (checked live 16.10.2026).
	ProjectID string
}

// Query is the filter as URL parameters.
func (f ImageFilter) Query() url.Values {
	q := url.Values{}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("name", f.Name)
	set("display_name", f.DisplayName)
	set("type", f.Type)
	set("availability_zone_id", f.AvailabilityZoneID)
	set("project_id", f.ProjectID)
	if f.Enabled != nil {
		q.Set("enabled", strconv.FormatBool(*f.Enabled))
	}
	if f.NeedGPU != nil {
		q.Set("need_gpu", strconv.FormatBool(*f.NeedGPU))
	}
	return q
}

// ZoneReady reports whether a VM can be created from the image in this
// zone: the zone is enabled (or says nothing) and the build is "created".
func ZoneReady(az ImageAvailZone) bool {
	return az.State == "created" && (az.Enabled == nil || *az.Enabled)
}

// ReadyZones are the zones the image can boot a VM in, in answer order.
func (i *Image) ReadyZones() []ImageAvailZone {
	var out []ImageAvailZone
	for _, az := range i.AvailZones {
		if ZoneReady(az) {
			out = append(out, az)
		}
	}
	return out
}

// Usable reports whether a VM can be created from the image: built and
// enabled in at least one zone, by the per-zone state when the answer has
// it, else by the legacy top-level status.
func (i *Image) Usable() bool {
	if len(i.AvailZones) > 0 {
		return len(i.ReadyZones()) > 0
	}
	switch strings.ToLower(i.Status) {
	case "deleted", "error", "creating":
		return false
	}
	return true
}

// VMFailed reports whether a VM status is a failure: "error", or the
// "error_<step>" the API gives when a step fails (ru.AZ-1 answered
// "error_creating" after 19 min in creating, cloud-e2e 15.10.2026).
func VMFailed(status string) bool {
	s := strings.ToLower(status)
	return s == "error" || strings.HasPrefix(s, "error_")
}

// KnownVMStates are the VM lifecycle states recognized from the compute API.
var KnownVMStates = []string{"running", "stopped", "error", "error_creating", "error_deleting", "creating", "starting", "stopping", "rebooting", "deleting", "updating", "rebuilding"}

// SafeVMStatus filters a cloud VM state through the allowlist so untrusted
// or secret-echoing cloud text cannot reach progress lines or answers.
func SafeVMStatus(status string) string {
	switch {
	case status == "active" || slices.Contains(KnownVMStates, status):
		return status
	case VMFailed(status):
		return "error"
	default:
		return "unknown"
	}
}

// VMIDStatus formats the parenthetical details for an existing VM: "id %q"
// when the cloud gave no status, or "id %q, status %q" ("id %q, статус %q"
// in Russian) when it did — matching nameTakenResult for disks and VPCs
// without fabricating "status unknown".
func VMIDStatus(id, status string) string {
	status = strings.TrimSpace(status)
	if status == "" {
		return fmt.Sprintf("id %q", id)
	}
	return i18n.Tf("id %q, status %q", "id %q, статус %q", id, status)
}

// ImageDetail contains full image info including required metadata fields.
type ImageDetail struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	Type        string `json:"type,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	Public      bool   `json:"public,omitempty"`
	CreatedTime string `json:"created_time,omitempty"`
	OS          string `json:"os"`
	Status      string `json:"status"`
	State       string `json:"state,omitempty"`
	MinCPU      int    `json:"min_cpu"`
	MinRAM      int    `json:"min_ram"`
	MinDisk     int    `json:"min_disk"`
	// Icon is the catalogue's SVG: kilobytes nobody reads in a terminal or
	// an agent's context; image_get gives it only with full=true.
	Icon string `json:"icon,omitempty"`
	// UserDataTemplate is the cloud-init template the platform renders when a
	// VM is created from this image; MetadataFields declares the values it
	// substitutes.
	UserDataTemplate string               `json:"user_data_template"`
	MetadataFields   []ImageMetadataField `json:"image_metadata"`
	// AvailZones carries the real build state: the top-level Status is often
	// empty, and an image is usable only once a zone reports "created".
	AvailZones []ImageAvailZone `json:"availability_zones"`
	// NotInProject is Image.NotInProject for an image read by UUID.
	NotInProject bool `json:"-"`
}

// ImageAvailZone is an image's per-zone build state and size.
type ImageAvailZone struct {
	AvailabilityZoneID   string `json:"availability_zone_id"`
	AvailabilityZoneName string `json:"availability_zone_name"`
	State                string `json:"state"`
	Size                 int64  `json:"size"`
	Uploaded             bool   `json:"uploaded"`
	Default              bool   `json:"default"`
	// Enabled is nil when the answer has no such field: then the image is
	// not dropped for it.
	Enabled *bool `json:"enabled,omitempty"`
}

// Ready reports whether the image finished building in at least one zone.
func (i *ImageDetail) Ready() bool {
	for _, az := range i.AvailZones {
		if az.State == "created" {
			return true
		}
	}
	return false
}

// ImageMetadataField describes a metadata field declared by an image. A
// field is required through its mandatory group: at least one field of each
// group must be filled. The catalogue's groups are dirty (a leading space,
// Russian, null), so compare them with images.NormGroup.
type ImageMetadataField struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	DisplayName     string `json:"display_name"`
	DisplayPosition int    `json:"display_position"`
	DisplayGroup    string `json:"display_group"`
	MandatoryGroup  string `json:"mandatory_group"`
	// MandatoryGroupDisplayName is the group's label in the console form.
	MandatoryGroupDisplayName string `json:"mandatory_group_display_name"`
	DefaultValue              string `json:"default_value"`
	FieldType                 string `json:"field_type"`
	Sensitive                 bool   `json:"sensitive"`
}

// FloatingIP represents a Cloud.ru floating (public) IP address.
// Interface/VM are raw because the list endpoint may return them as nested
// objects, strings, or omit them; presence is what signals "in use".
type FloatingIP struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	IPAddress   string          `json:"ip_address"`
	ProjectID   string          `json:"project_id,omitempty"`
	State       string          `json:"state"`
	Status      string          `json:"status,omitempty"`
	Interface   json.RawMessage `json:"interface,omitempty"`
	VM          json.RawMessage `json:"vm,omitempty"`
	Description string          `json:"description,omitempty"`
	// NATGateway: the SNAT gateway the address belongs to
	// (PublicFloatingIpResponse.nat_gateway). Such an address is the
	// gateway's: it cannot be released on its own (DELETE answers 422
	// floating_ip_address_is_used_by_nat_gateway; docs, «Публичные
	// IP-адреса», FAQ).
	NATGateway json.RawMessage `json:"nat_gateway,omitempty"`
	// Zone is the zone of the address (PublicFloatingIpResponse.
	// availability_zone); nil when the answer does not name it.
	Zone *ZoneRef `json:"availability_zone,omitempty"`
}

// UnmarshalJSON decodes a FloatingIP while rejecting duplicate JSON keys and
// ambiguous or conflicting project identity fields across project_id,
// projectId, projectID, project_uuid, and nested project.* representations.
func (f *FloatingIP) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	fields, ok := decodeUniqueObject(trimmed)
	if !ok {
		return errors.New(i18n.T("ambiguous or invalid floating IP JSON object", "неоднозначный или некорректный JSON-объект плавающего IP"))
	}
	projectID, ok := extractObjectProjectID(fields)
	if !ok {
		return errors.New(i18n.T("ambiguous or conflicting project identity in floating IP response", "неоднозначный или противоречивый идентификатор проекта в ответе плавающего IP"))
	}
	type floatingIPAlias FloatingIP
	var decoded floatingIPAlias
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return err
	}
	decoded.ProjectID = projectID
	*f = FloatingIP(decoded)
	return nil
}

// EffectiveState returns the trimmed state of the floating IP: State when
// non-blank, otherwise Status.
func (f FloatingIP) EffectiveState() string {
	if s := strings.TrimSpace(f.State); s != "" {
		return s
	}
	return strings.TrimSpace(f.Status)
}

// DeletingState reports whether status is Cloud.ru's own delete under way
// (DELETING, ERASING).
func DeletingState(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DELETING", "ERASING":
		return true
	}
	return false
}

// FloatingIPOwnerRefs summarizes every structural owner reference carried on a
// floating IP card across vm, interface, interface.vm, interface.vm_id,
// nat_gateway, and interface.nat_gateway.
type FloatingIPOwnerRefs struct {
	VMIDs             []string
	IfaceIDs          []string
	NATGateway        bool
	Conflicting       bool
	HasUnidentifiedVM bool
}

func appendCanonicalID(ids *[]string, raw string) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return
	}
	want := projectscope.Canonical(id)
	for _, existing := range *ids {
		if projectscope.Canonical(existing) == want {
			return
		}
	}
	*ids = append(*ids, id)
}

func extractVMRefsFromRaw(raw json.RawMessage, dst *[]string) (unidentified, malformed bool) {
	if isEmptyRaw(raw) {
		return false, false
	}
	trimmed := bytes.TrimSpace(raw)
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		if strings.TrimSpace(s) != "" {
			appendCanonicalID(dst, s)
		}
		return false, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil {
		return false, true
	}
	found := false
	for _, k := range []string{"id", "vm_id"} {
		v, ok := obj[k]
		if !ok || isEmptyRaw(v) {
			continue
		}
		var id string
		if json.Unmarshal(v, &id) != nil || strings.TrimSpace(id) == "" {
			malformed = true
			continue
		}
		appendCanonicalID(dst, id)
		found = true
	}
	if !found && !malformed {
		unidentified = true
	}
	return unidentified, malformed
}

// OwnerRefs inspects all structural owner references on f (vm, interface,
// interface.vm, interface.vm_id, nat_gateway, and interface.nat_gateway).
// Conflicting is true when multiple distinct VM IDs or interface IDs appear on
// the same card or when a non-empty structural reference is malformed.
func (f FloatingIP) OwnerRefs() FloatingIPOwnerRefs {
	var refs FloatingIPOwnerRefs
	if !isEmptyRaw(f.NATGateway) {
		refs.NATGateway = true
	}
	if unid, bad := extractVMRefsFromRaw(f.VM, &refs.VMIDs); unid || bad {
		if unid {
			refs.HasUnidentifiedVM = true
		}
		if bad {
			refs.Conflicting = true
		}
	}
	if !isEmptyRaw(f.Interface) {
		trimmed := bytes.TrimSpace(f.Interface)
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			if strings.TrimSpace(s) != "" {
				appendCanonicalID(&refs.IfaceIDs, s)
			}
		} else {
			var obj map[string]json.RawMessage
			if json.Unmarshal(trimmed, &obj) != nil {
				refs.Conflicting = true
			} else {
				if natRaw, ok := obj["nat_gateway"]; ok && !isEmptyRaw(natRaw) {
					refs.NATGateway = true
				}
				for _, k := range []string{"id", "interface_id"} {
					v, ok := obj[k]
					if !ok || isEmptyRaw(v) {
						continue
					}
					var id string
					if json.Unmarshal(v, &id) != nil || strings.TrimSpace(id) == "" {
						refs.Conflicting = true
						continue
					}
					appendCanonicalID(&refs.IfaceIDs, id)
				}
				if vmRaw, ok := obj["vm"]; ok {
					if unid, bad := extractVMRefsFromRaw(vmRaw, &refs.VMIDs); unid || bad {
						if unid {
							refs.HasUnidentifiedVM = true
						}
						if bad {
							refs.Conflicting = true
						}
					}
				}
				if vmIDRaw, ok := obj["vm_id"]; ok {
					if unid, bad := extractVMRefsFromRaw(vmIDRaw, &refs.VMIDs); unid || bad {
						refs.Conflicting = true
					}
				}
			}
		}
	}
	if len(refs.VMIDs) > 1 || len(refs.IfaceIDs) > 1 {
		refs.Conflicting = true
	}
	return refs
}

// BoundVMIDs returns all distinct non-empty structured VM identifiers present
// in f.VM, f.Interface.vm_id, and f.Interface.vm in deterministic order.
// Arbitrary text fields (such as name or description) are never matched.
func (f FloatingIP) BoundVMIDs() []string {
	return f.OwnerRefs().VMIDs
}

// HasConflictingVMIDs reports whether f carries more than one distinct
// structured VM identifier across f.VM, f.Interface.vm_id, and f.Interface.vm.
func (f FloatingIP) HasConflictingVMIDs() bool {
	return len(f.BoundVMIDs()) > 1
}

// BoundVMID returns the unique structured VM identifier bound to this floating
// IP across f.VM, f.Interface.vm_id, and f.Interface.vm. If those fields
// disagree, it returns "".
func (f FloatingIP) BoundVMID() string {
	ids := f.BoundVMIDs()
	if len(ids) != 1 {
		return ""
	}
	return ids[0]
}

// parseInterfaceID extracts the structured interface identifier from
// f.Interface and reports whether f.Interface (and any present interface.id)
// is structurally valid. A genuinely absent, null, or empty interface.id
// returns ("", true); a present value of an invalid type (for example a number,
// boolean, object, array, or whitespace-only string) returns ("", false).
func (f FloatingIP) parseInterfaceID() (string, bool) {
	if isEmptyRaw(f.Interface) {
		return "", true
	}
	trimmed := bytes.TrimSpace(f.Interface)
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		id := strings.TrimSpace(s)
		if id == "" {
			return "", false
		}
		return id, true
	}
	if trimmed[0] == '{' {
		var obj struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return "", false
		}
		if obj.ID != "" && strings.TrimSpace(obj.ID) == "" {
			return "", false
		}
		refs := f.OwnerRefs()
		if len(refs.IfaceIDs) > 1 {
			return "", false
		}
		if len(refs.IfaceIDs) == 1 {
			return refs.IfaceIDs[0], true
		}
		return strings.TrimSpace(obj.ID), true
	}
	return "", false
}

// BoundInterfaceID returns the structured interface identifier bound to this
// floating IP from f.Interface (a JSON string or object with an "id" field).
func (f FloatingIP) BoundInterfaceID() string {
	id, ok := f.parseInterfaceID()
	if !ok {
		return ""
	}
	return id
}

// BoundTo reports whether the floating IP is unambiguously bound to id — either
// as the structured VM ID or as the structured interface ID. Cards carrying
// conflicting structured VM identifiers or malformed interface IDs never match.
func (f FloatingIP) BoundTo(id string) bool {
	return f.BoundToAny(id)
}

// ReferencesAny also detects a candidate on a conflicting card so callers
// can report the conflict rather than treating the address as absent.
func (refs FloatingIPOwnerRefs) ReferencesAny(ids ...string) bool {
	for _, id := range ids {
		want := projectscope.Canonical(id)
		if want == "" {
			continue
		}
		for _, got := range refs.VMIDs {
			if projectscope.Canonical(got) == want {
				return true
			}
		}
		for _, got := range refs.IfaceIDs {
			if projectscope.Canonical(got) == want {
				return true
			}
		}
	}
	return false
}

// SameFloatingIPID reports whether two non-empty floating IP identifiers refer
// to the same resource after trimming surrounding whitespace and folding valid
// UUIDs to lowercase. Opaque non-UUID identifiers remain case-sensitive.
func SameFloatingIPID(a, b string) bool {
	return projectscope.SameResourceID(a, b)
}

// HasResourceIdentity reports whether f carries a non-empty state and a
// non-empty ID matching expectedID (when expectedID is non-empty).
func (f FloatingIP) HasResourceIdentity(expectedID string) bool {
	return strings.TrimSpace(f.ID) != "" && (strings.TrimSpace(expectedID) == "" || SameFloatingIPID(f.ID, expectedID)) && f.EffectiveState() != ""
}

// OwnerRefsConsistentWithVM reports whether every structural owner reference
// on f (nat_gateway, vm, interface.id, interface.vm_id, interface.vm,
// interface.nat_gateway) is consistent with vmID and free of foreign,
// conflicting, or malformed non-empty owner references.
func (f FloatingIP) OwnerRefsConsistentWithVM(vmID string) bool {
	if vmID == "" || f.OnNATGateway() || f.OwnerRefs().Conflicting {
		return false
	}
	if !isEmptyRaw(f.VM) {
		id, ok := parseRawID(f.VM)
		if !ok || !projectscope.SameResourceID(id, vmID) {
			return false
		}
	}
	if !isEmptyRaw(f.Interface) {
		if _, ok := f.parseInterfaceID(); !ok {
			return false
		}
		var str string
		if json.Unmarshal(f.Interface, &str) != nil {
			var obj struct {
				ID         string          `json:"id"`
				VMID       string          `json:"vm_id"`
				VM         json.RawMessage `json:"vm"`
				NATGateway json.RawMessage `json:"nat_gateway"`
			}
			if json.Unmarshal(f.Interface, &obj) != nil {
				return false
			}
			if !isEmptyRaw(obj.NATGateway) {
				return false
			}
			if obj.VMID != "" && strings.TrimSpace(obj.VMID) == "" {
				return false
			}
			if id := strings.TrimSpace(obj.VMID); id != "" && !projectscope.SameResourceID(id, vmID) {
				return false
			}
			if !isEmptyRaw(obj.VM) {
				id, ok := parseRawID(obj.VM)
				if !ok || !projectscope.SameResourceID(id, vmID) {
					return false
				}
			}
		}
	}
	return true
}

// BoundElsewhere reports whether f is bound to a NAT gateway (including via
// interface.nat_gateway), carries conflicting or malformed structured owner
// references, names a different VM, or names a different interface than ifaceID.
func (f FloatingIP) BoundElsewhere(vmID, ifaceID string) bool {
	if f.OnNATGateway() {
		return true
	}
	if vmID != "" {
		if !f.OwnerRefsConsistentWithVM(vmID) {
			return true
		}
	} else if f.HasConflictingVMIDs() {
		return true
	}
	gotIface, ok := f.parseInterfaceID()
	if !ok {
		return true
	}
	if gotIface != "" && ifaceID != "" && !projectscope.SameResourceID(gotIface, ifaceID) {
		return true
	}
	return false
}

// ConfirmedIPAddress trims whitespace and validates raw as an IP address
// (without a zone suffix) via netip.ParseAddr. Shared across deploy,
// provision, and deploy_apply so all floating IP checks enforce one rule.
func ConfirmedIPAddress(raw string) (string, bool) {
	ip := strings.TrimSpace(raw)
	if ip == "" {
		return "", false
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Zone() != "" {
		return "", false
	}
	return ip, true
}

// ConfirmedOnVM reports whether f is confirmed attached to vmID (or its
// interface ifaceID) in an explicit active/in_use state with matching FIP ID
// and mutually consistent structured VM and interface identifiers.
func (f FloatingIP) ConfirmedOnVM(expectedFIPID, vmID, ifaceID string) bool {
	if vmID == "" || !f.OwnerRefsConsistentWithVM(vmID) || strings.TrimSpace(f.ID) == "" {
		return false
	}
	if strings.TrimSpace(expectedFIPID) != "" && !SameFloatingIPID(f.ID, expectedFIPID) {
		return false
	}
	switch f.EffectiveState() {
	case "in_use", "active":
	default:
		return false
	}
	vmIDs := f.BoundVMIDs()
	if len(vmIDs) > 1 {
		return false
	}
	gotVM := ""
	if len(vmIDs) == 1 {
		gotVM = vmIDs[0]
	}
	gotIface, ok := f.parseInterfaceID()
	if !ok {
		return false
	}
	if gotVM != "" && !projectscope.SameResourceID(gotVM, vmID) {
		return false
	}
	if gotIface != "" && (ifaceID == "" || !projectscope.SameResourceID(gotIface, ifaceID)) {
		return false
	}
	return projectscope.SameResourceID(gotVM, vmID) || projectscope.SameResourceID(gotIface, ifaceID)
}

func parseRawID(raw json.RawMessage) (string, bool) {
	id, state := ParseRawID(raw)
	return id, state == RefID
}

// BoundVM combines the direct and nested VM references. Unknown or
// conflicting owners must not authorize cleanup via an interface match.
func (f FloatingIP) BoundVM() (string, RefState) {
	refs := f.OwnerRefs()
	if refs.Conflicting || refs.HasUnidentifiedVM || (refs.NATGateway && len(refs.VMIDs) != 0) {
		return "", RefUnknown
	}
	id, state := ParseRawID(f.VM)
	if state == RefUnknown || isEmptyRaw(f.Interface) {
		return id, state
	}
	if len(refs.VMIDs) == 1 {
		id = refs.VMIDs[0]
		if !f.OwnerRefsConsistentWithVM(id) {
			return "", RefUnknown
		}
		return id, RefID
	}
	return "", RefEmpty
}

// BoundInterface parses f.Interface as an object {"id":...} or string ID,
// returning its normalized ID and parse state.
func (f FloatingIP) BoundInterface() (string, RefState) {
	return ParseRawID(f.Interface)
}

// BoundNATGateway parses f.NATGateway as an object {"id":...} or string ID,
// returning its normalized ID and parse state.
func (f FloatingIP) BoundNATGateway() (string, RefState) {
	return ParseRawID(f.NATGateway)
}

// BoundToAny reports whether f is bound by parsed VM or interface ID to any of
// the given IDs.
func (f FloatingIP) BoundToAny(ids ...string) bool {
	vmID, vmSt := f.BoundVM()
	ifID, ok := f.parseInterfaceID()
	if vmSt == RefUnknown || !ok {
		return false
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if (vmSt == RefID && projectscope.SameResourceID(vmID, id)) || projectscope.SameResourceID(ifID, id) {
			return true
		}
	}
	return false
}

// BoundToOtherVM reports whether f explicitly names a different VM than vmID.
func (f FloatingIP) BoundToOtherVM(vmID string) bool {
	vmID = strings.TrimSpace(vmID)
	bound, st := f.BoundVM()
	return vmID != "" && st == RefID && !projectscope.SameResourceID(bound, vmID)
}

// Bound reports an address the answer binds to a VM or its interface.
func (f FloatingIP) Bound() bool { return !isEmptyRaw(f.VM) || !isEmptyRaw(f.Interface) }

// Pending reports an address still being created or attached, not bound
// to anything yet: one a create that named an interface has just made.
func (f FloatingIP) Pending() bool {
	st := strings.ToLower(f.EffectiveState())
	return isEmptyRaw(f.VM) && isEmptyRaw(f.Interface) && (st == "creating" || st == "attaching")
}

// OnNATGateway reports an address bound to a SNAT gateway (top-level or nested
// inside interface.nat_gateway).
func (f FloatingIP) OnNATGateway() bool {
	if !isEmptyRaw(f.NATGateway) {
		return true
	}
	return f.OwnerRefs().NATGateway
}

// Available reports whether this floating IP can be attached to a new VM.
// Mirrors the Python reference: state=="available", or no interface/vm bound
// (some tenants omit the state field on the list endpoint). An address of a
// SNAT gateway is in use whatever its state. Any other state is not free
// either (FloatingIpState: in_use, creating, attaching, detaching, updating,
// deleting, error*): an address stuck in error_deleting has no binding but
// can be neither attached nor deleted (cloud-e2e 17.10.2026, register NET-7).
func (f FloatingIP) Available() bool {
	if f.OnNATGateway() || f.Bound() {
		return false
	}
	switch strings.ToLower(f.EffectiveState()) {
	case "available", "":
		return true
	}
	return false
}

func isEmptyRaw(r json.RawMessage) bool {
	s := strings.TrimSpace(string(r))
	return s == "" || s == "null" || s == "\"\"" || s == "{}" || s == "[]"
}

// CreateFloatingIPRequest contains parameters for floating IP creation.
type CreateFloatingIPRequest struct {
	Description        string `json:"description,omitempty"`
	Name               string `json:"name"`
	ProjectID          string `json:"project_id"`
	InterfaceID        string `json:"interface_id,omitempty"` // empty: a free FIP, attached later
	AvailabilityZoneID string `json:"availability_zone_id"`
}

// VMDetail is the full VM representation from the API including interfaces.
type VMDetail struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	State      string        `json:"state"`
	Interfaces []VMInterface `json:"interfaces"`
	// InterfacesUnknown is true when the JSON payload omitted the "interfaces"
	// field or returned null, distinct from an explicit empty array
	// "interfaces": [] confirming the VM has no interfaces.
	InterfacesUnknown bool `json:"-"`
	// Image is the image the VM was made of (image{id,name} of the card;
	// the item of the list of VMs carries none).
	Image *ZoneRef `json:"image,omitempty"`
	// Flavor is the configuration the VM runs with (FlavorMiniResponse of
	// the card: id, name, cpu, ram, gpu, oversubscription, free_tier,
	// flavor_type); nil when the answer carries none.
	Flavor *Flavor `json:"flavor,omitempty"`
	// Zone is the availability zone of the VM (availability_zone{id,name}
	// of the card); nil when the answer carries none.
	Zone *ZoneRef `json:"availability_zone,omitempty"`
	// SerialReady is is_serial_ready of the card: the serial console is
	// ready on the VM; nil when the answer carries none (vm_console).
	SerialReady *bool `json:"is_serial_ready,omitempty"`
}

// UnmarshalJSON decodes a VM card and tracks whether "interfaces" was omitted
// or null (InterfacesUnknown), distinct from an explicit empty array
// "interfaces": [].
func (d *VMDetail) UnmarshalJSON(b []byte) error {
	type plain VMDetail
	var raw struct {
		plain
		Interfaces json.RawMessage `json:"interfaces"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*d = VMDetail(raw.plain)
	trimmed := bytes.TrimSpace(raw.Interfaces)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		d.Interfaces = nil
		d.InterfacesUnknown = true
		return nil
	}
	var ifaces []VMInterface
	if err := json.Unmarshal(trimmed, &ifaces); err != nil {
		return err
	}
	d.Interfaces = ifaces
	d.InterfacesUnknown = false
	return nil
}

// PrimaryInterfaceID returns the ID of the VM's primary interface (preferring
// one in "created" state), falling back to the sole interface ID when only one
// interface is present and none is marked primary.
func (d *VMDetail) PrimaryInterfaceID() string {
	if d == nil {
		return ""
	}
	for _, in := range d.Interfaces {
		if in.Primary && in.State == "created" && in.ID != "" {
			return in.ID
		}
	}
	for _, in := range d.Interfaces {
		if in.Primary && in.ID != "" {
			return in.ID
		}
	}
	if len(d.Interfaces) == 1 && d.Interfaces[0].ID != "" {
		return d.Interfaces[0].ID
	}
	return ""
}

// AttachedFloatingIP is the address and ID of the first unambiguous floating
// IP bound to one of the VM's interfaces, or empty strings.
func (d *VMDetail) AttachedFloatingIP() (ip, id string) {
	for _, in := range d.Interfaces {
		if in.HasConflictingFloatingIPIDs() {
			continue
		}
		if in.FloatingIP != nil && in.FloatingIP.IPAddress != "" {
			return in.FloatingIP.IPAddress, in.ResolvedFloatingIPID()
		}
	}
	return "", ""
}

// InterfaceFIPConflict describes an intra-interface mismatch between
// floating_ip_id and floating_ip.id on a VM network interface.
type InterfaceFIPConflict struct {
	InterfaceID string
	FlatID      string
	NestedID    string
}

// PrimaryInterface returns the VM's primary interface, falling back to the
// first interface when none is explicitly marked primary, or nil when the VM
// reports no interfaces.
func (d *VMDetail) PrimaryInterface() *VMInterface {
	if d == nil || len(d.Interfaces) == 0 {
		return nil
	}
	for i := range d.Interfaces {
		if d.Interfaces[i].Primary {
			return &d.Interfaces[i]
		}
	}
	return &d.Interfaces[0]
}

// PrimaryInterfaceCount returns the number of VM interfaces explicitly marked
// primary=true.
func (d *VMDetail) PrimaryInterfaceCount() int {
	if d == nil {
		return 0
	}
	n := 0
	for i := range d.Interfaces {
		if d.Interfaces[i].Primary {
			n++
		}
	}
	return n
}

// ExplicitPrimaryInterface returns the single VM interface explicitly marked
// primary=true, or nil when no interface is marked primary or when multiple
// interfaces claim primary=true.
func (d *VMDetail) ExplicitPrimaryInterface() *VMInterface {
	if d == nil || len(d.Interfaces) == 0 {
		return nil
	}
	var primary *VMInterface
	for i := range d.Interfaces {
		if d.Interfaces[i].Primary {
			if primary != nil {
				return nil
			}
			primary = &d.Interfaces[i]
		}
	}
	return primary
}

// ConflictingFloatingIPInterface checks the VM's interfaces (primary first) and
// returns the first interface whose floating_ip_id and floating_ip.id disagree.
func (d *VMDetail) ConflictingFloatingIPInterface() *InterfaceFIPConflict {
	if d == nil || len(d.Interfaces) == 0 {
		return nil
	}
	check := func(in VMInterface) *InterfaceFIPConflict {
		if !in.HasConflictingFloatingIPIDs() {
			return nil
		}
		return &InterfaceFIPConflict{
			InterfaceID: in.ID,
			FlatID:      strings.TrimSpace(in.FloatingIPID),
			NestedID:    strings.TrimSpace(in.FloatingIP.ID),
		}
	}
	primaryIdx := -1
	for i := range d.Interfaces {
		if d.Interfaces[i].Primary {
			primaryIdx = i
			if c := check(d.Interfaces[i]); c != nil {
				return c
			}
			break
		}
	}
	for i := range d.Interfaces {
		if i == primaryIdx {
			continue
		}
		if c := check(d.Interfaces[i]); c != nil {
			return c
		}
	}
	return nil
}

// PrimaryFloatingIPMismatch checks whether the VM's primary interface (or the
// first interface when fallbackToFirst is true and none is marked primary)
// carries a floating IP with a missing ID or an ID that disagrees with
// expectedFIPID.
func (d *VMDetail) PrimaryFloatingIPMismatch(expectedFIPID string, fallbackToFirst bool) (ifaceID, gotID string, missingID bool) {
	if d == nil || len(d.Interfaces) == 0 {
		return "", "", false
	}
	var primary *VMInterface
	for i := range d.Interfaces {
		if d.Interfaces[i].Primary {
			primary = &d.Interfaces[i]
			break
		}
	}
	if primary == nil {
		if !fallbackToFirst {
			return "", "", false
		}
		primary = &d.Interfaces[0]
	}
	if primary.FloatingIP == nil && strings.TrimSpace(primary.FloatingIPID) == "" {
		return "", "", false
	}
	resolved := primary.ResolvedFloatingIPID()
	if resolved == "" {
		return primary.ID, "", true
	}
	if strings.TrimSpace(expectedFIPID) != "" && !SameFloatingIPID(resolved, expectedFIPID) {
		return primary.ID, resolved, false
	}
	return "", "", false
}

// VMInterface represents a network interface attached to a VM.
//
// The API's ip_address carries the PRIVATE (subnet-internal) address when
// Type=="regular", and a directly-attached PUBLIC address when
// Type=="direct_ip". A regular interface may additionally have a FloatingIP
// (the public address bound to it). Callers that need a VM's private vs public
// IP must branch on Type — see handleVMGet.
type VMInterface struct {
	ID           string           `json:"id"`
	Name         string           `json:"name,omitempty"`
	IPAddress    string           `json:"ip_address"`
	Type         string           `json:"type,omitempty"` // "regular" | "direct_ip"
	Primary      bool             `json:"primary"`
	State        string           `json:"state"`
	FloatingIPID string           `json:"floating_ip_id,omitempty"`
	FloatingIP   *IfaceFloatingIP `json:"floating_ip,omitempty"`
}

// HasConflictingFloatingIPIDs reports whether the interface carries two
// distinct non-empty floating IP identifiers in floating_ip_id and
// floating_ip.id (comparing valid UUIDs case-insensitively).
func (in VMInterface) HasConflictingFloatingIPIDs() bool {
	flatID := strings.TrimSpace(in.FloatingIPID)
	nestedID := ""
	if in.FloatingIP != nil {
		nestedID = strings.TrimSpace(in.FloatingIP.ID)
	}
	return flatID != "" && nestedID != "" && !SameFloatingIPID(flatID, nestedID)
}

// ResolvedFloatingIPID returns the single unambiguous floating IP identifier
// carried by the interface across floating_ip_id and floating_ip.id, or ""
// when neither is set or they disagree.
func (in VMInterface) ResolvedFloatingIPID() string {
	if in.HasConflictingFloatingIPIDs() {
		return ""
	}
	if in.FloatingIP != nil {
		if id := projectscope.Canonical(in.FloatingIP.ID); id != "" {
			return id
		}
	}
	return projectscope.Canonical(in.FloatingIPID)
}

// IfaceFloatingIP is the public (floating) IP bound to an interface.
type IfaceFloatingIP struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	IPAddress string `json:"ip_address"`
	State     string `json:"state"`
	Status    string `json:"status,omitempty"`
}

// EffectiveState returns the trimmed state of the interface floating IP:
// State when non-blank, otherwise Status.
func (f IfaceFloatingIP) EffectiveState() string {
	if s := strings.TrimSpace(f.State); s != "" {
		return s
	}
	return strings.TrimSpace(f.Status)
}

// paginatedResponse wraps paginated API responses.
type paginatedResponse[T any] struct {
	Items  []T `json:"items"`
	Total  int `json:"total"`
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
}
