package models

// Action is what a rule does with what it matches.
type Action string

const (
	ActionAllow Action = "allow"
	ActionDeny  Action = "deny"
)

// DestinationKind says how a rule names where a packet is going.
type DestinationKind string

const (
	// DestinationCIDR is an address or a prefix, as 1.2.3.4 or 10.0.0.0/8.
	DestinationCIDR DestinationKind = "cidr"
	// DestinationDomain is a host name, resolved when the policy is applied; a wildcard label (*.example.com, www.*.com, or * alone) is matched by the proxy only.
	DestinationDomain DestinationKind = "domain"
	// DestinationDomainSuffix is a host name and everything under it. Only the proxy can match it.
	DestinationDomainSuffix DestinationKind = "domain-suffix"
	// DestinationGroup is a named set of prefixes; any is the only one.
	DestinationGroup DestinationKind = "group"
	// DestinationVPN is what one VPN of the sandbox carries, by the VPN's name: all of it, or Target alone.
	DestinationVPN DestinationKind = "vpn"
)

// Destination is where a rule applies.
type Destination struct {
	Kind  DestinationKind `json:"kind" enum:"cidr,domain,domain-suffix,group,vpn"`
	Value string          `json:"value"`
	// Target is only for a vpn, as a rule spells it: 10.0.0.5/32, db.corp.internal or suffix:corp.internal.
	Target string `json:"target,omitempty" doc:"The one address, range or name behind the VPN, for a rule that does not open all of it."`
}

// Rule is one line of a policy. Protocol empty means every protocol, and then Ports is empty too.
type Rule struct {
	Action      Action      `json:"action" enum:"allow,deny"`
	Destination Destination `json:"destination"`
	Protocol    string      `json:"protocol,omitempty" enum:"tcp,udp" doc:"Absent for a rule over every protocol."`
	Ports       []int       `json:"ports,omitempty"`
}

// Policy is an ordered list of rules. The first match wins, and what matches nothing is dropped.
type Policy struct {
	Name  string `json:"name"`
	Rules []Rule `json:"rules"`
}
