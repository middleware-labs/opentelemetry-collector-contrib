// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"net/netip"
	"strconv"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// The name tables are the upstream netflowreceiver's (parser.go), so both
// receivers name protocols the same way.

var (

	// https://www.iana.org/assignments/ieee-802-numbers/ieee-802-numbers.xhtml#ieee-802-numbers-1
	etypeNames = map[uint32]string{
		0x806:  "arp",
		0x800:  "ipv4",
		0x814c: "snmp",
		0x86dd: "ipv6",
		0x8847: "mpls",
		0x888e: "eapol",
		0x88cc: "lldp",
		0x88e5: "macsec",
		0x88f5: "mvrp",
		0x88f7: "ptp",
		0xa0ed: "6lowpan",
	}

	// https://www.iana.org/assignments/protocol-numbers/protocol-numbers.xhtml
	transportProtocolNames = map[uint32]string{
		0:   "hopopt",
		1:   "icmp",
		2:   "igmp",
		3:   "ggp",
		4:   "ipv4",
		5:   "st",
		6:   "tcp",
		7:   "cbt",
		8:   "egp",
		9:   "igp",
		10:  "bbn-rcc-mon",
		11:  "nvp-ii",
		12:  "pup",
		13:  "argus",
		14:  "emcon",
		15:  "xnet",
		16:  "chaos",
		17:  "udp",
		18:  "mux",
		19:  "dcn-meas",
		20:  "hmp",
		21:  "prm",
		22:  "xns-idp",
		23:  "trunk-1",
		24:  "trunk-2",
		25:  "leaf-1",
		26:  "leaf-2",
		27:  "rdp",
		28:  "irtp",
		29:  "iso-tp4",
		30:  "netblt",
		31:  "mfe-nsp",
		32:  "merit-inp",
		33:  "dccp",
		34:  "3pc",
		35:  "idpr",
		36:  "xtp",
		37:  "ddp",
		38:  "idpr-cmtp",
		39:  "tp++",
		40:  "il",
		41:  "ipv6",
		42:  "sdrp",
		43:  "ipv6-route",
		44:  "ipv6-frag",
		45:  "idrp",
		46:  "rsvp",
		47:  "gre",
		48:  "dsr",
		49:  "bna",
		50:  "esp",
		51:  "ah",
		52:  "i-nlsp",
		53:  "swipe",
		54:  "narp",
		55:  "min-ipv4",
		56:  "tlsp",
		57:  "skip",
		58:  "ipv6-icmp",
		59:  "ipv6-nonxt",
		60:  "ipv6-opts",
		61:  "any-host-internal-protocol",
		62:  "cftp",
		63:  "any-local-network",
		64:  "sat-expak",
		65:  "kryptolan",
		66:  "rvd",
		67:  "ippc",
		68:  "any-distributed-file-system",
		69:  "sat-mon",
		70:  "visa",
		71:  "ipcv",
		72:  "cpnx",
		73:  "cphb",
		74:  "wsn",
		75:  "pvp",
		76:  "br-sat-mon",
		77:  "sun-nd",
		78:  "wb-mon",
		79:  "wb-expak",
		80:  "iso-ip",
		81:  "vmtp",
		82:  "secure-vmtp",
		83:  "vines",
		84:  "iptm",
		85:  "nsfnet-igp",
		86:  "dgp",
		87:  "tcf",
		88:  "eigrp",
		89:  "ospfigp",
		90:  "sprite-rpc",
		91:  "larp",
		92:  "mtp",
		93:  "ax.25",
		94:  "ipip",
		95:  "micp",
		96:  "scc-sp",
		97:  "etherip",
		98:  "encap",
		99:  "any-private-encryption-scheme",
		100: "gmtp",
		101: "ifmp",
		102: "pnni",
		103: "pim",
		104: "aris",
		105: "scps",
		106: "qnx",
		107: "a/n",
		108: "ipcomp",
		109: "snp",
		110: "compaq-peer",
		111: "ipx-in-ip",
		112: "vrrp",
		113: "pgm",
		114: "any-0-hop-protocol",
		115: "l2tp",
		116: "ddx",
		117: "iatp",
		118: "stp",
		119: "srp",
		120: "uti",
		121: "smp",
		122: "sm",
		123: "ptp",
		124: "isis over ipv4",
		125: "fire",
		126: "crtp",
		127: "crudp",
		128: "sscopmce",
		129: "iplt",
		130: "sps",
		131: "pipe",
		132: "sctp",
		133: "fc",
		134: "rsvp-e2e-ignore",
		135: "mobility header",
		136: "udplite",
		137: "mpls-in-ip",
		138: "manet",
		139: "hip",
		140: "shim6",
		141: "wesp",
		142: "rohc",
		143: "ethernet",
		144: "aggfrag",
		145: "nsh",
	}

	// flowTypeNames are the Datadog agent's flow type values
	// (comp/netflow/common.FlowType), so flows filter the same way.
	flowTypeNames = map[int32]string{
		0: "unknown",
		1: "sflow5",
		2: "netflow5",
		3: "netflow9",
		4: "ipfix",
	}

	// dscpNames are the Datadog agent's DSCP names (comp/netflow/format).
	dscpNames = map[uint32]string{
		0: "CS0", 1: "LE", 8: "CS1", 10: "AF11", 12: "AF12", 14: "AF13",
		16: "CS2", 18: "AF21", 20: "AF22", 22: "AF23", 24: "CS3", 26: "AF31",
		28: "AF32", 30: "AF33", 32: "CS4", 34: "AF41", 36: "AF42", 38: "AF43",
		40: "CS5", 44: "VOICE-ADMIT", 45: "NQB", 46: "EF", 48: "CS6", 56: "CS7",
	}

	// tcpFlagNames are in bit order, as the Datadog agent lists them.
	tcpFlagNames = []string{"FIN", "SYN", "RST", "PSH", "ACK", "URG"}
)

func getEtypeName(etype uint32) string {
	if name, ok := etypeNames[etype]; ok {
		return name
	}
	return "unknown"
}

func getTransportName(proto uint32) string {
	if name, ok := transportProtocolNames[proto]; ok {
		return name
	}
	return "unknown"
}

// dscpName names the DSCP of a ToS byte (its top 6 bits), as the Datadog
// agent does: DSCP-<n> when the code point has no name.
func dscpName(tos uint32) string {
	if name, ok := dscpNames[tos>>2]; ok {
		return name
	}
	return "DSCP-" + strconv.FormatUint(uint64(tos>>2), 10)
}

// tcpFlagList names the flags set in a TCP flags byte (FIN to URG), e.g. 0x12
// is [SYN ACK].
func tcpFlagList(flags uint32) []string {
	var out []string
	for i, name := range tcpFlagNames {
		if flags&(1<<i) != 0 {
			out = append(out, name)
		}
	}
	return out
}

// portString formats a port as the Datadog agent does: "*" for a rolled-up
// (ephemeral) port.
func portString(port int32) string {
	if port == flowagg.EphemeralPort {
		return "*"
	}
	return strconv.Itoa(int(port))
}

// cidr is the network of an address and prefix length, as the Datadog agent
// formats masks: 10.1.2.3 with 16 is 10.1.0.0/16. Without a usable address it
// is only /<length>.
func cidr(a netip.Addr, bits uint32) string {
	if a.IsValid() && int(bits) <= a.BitLen() {
		if p, err := a.Prefix(int(bits)); err == nil {
			return p.String()
		}
	}
	return "/" + strconv.FormatUint(uint64(bits), 10)
}

func getFlowTypeName(flowType int32) string {
	if name, ok := flowTypeNames[flowType]; ok {
		return name
	}
	return "unknown"
}
