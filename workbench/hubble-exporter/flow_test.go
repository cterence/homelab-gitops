package main

import (
	"fmt"
	"testing"
	"time"

	flowpb "github.com/cilium/cilium/api/v1/flow"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func flow(srcNS, srcPod, dstIP string, mut ...func(*flowpb.Flow)) *flowpb.Flow {
	fl := &flowpb.Flow{
		Time:    timestamppb.New(time.Now()),
		Verdict: flowpb.Verdict_FORWARDED,
		IP:      &flowpb.IP{Source: "10.244.1.1", Destination: dstIP},
		Source:  &flowpb.Endpoint{Namespace: srcNS, PodName: srcPod},
	}
	for _, m := range mut {
		m(fl)
	}

	return fl
}

func withDst(ep *flowpb.Endpoint) func(*flowpb.Flow) {
	return func(f *flowpb.Flow) { f.Destination = ep }
}

func withTCP(dstPort uint32) func(*flowpb.Flow) {
	return func(f *flowpb.Flow) {
		f.L4 = &flowpb.Layer4{Protocol: &flowpb.Layer4_TCP{TCP: &flowpb.TCP{DestinationPort: dstPort}}}
	}
}

func TestFlowPair(t *testing.T) {
	const podCIDR, nodeCIDR = "10.244.0.0/16", "192.168.1.0/24"

	tests := []struct {
		name string
		fl   *flowpb.Flow
		want Pair
		ok   bool
	}{
		{
			"pod to pod",
			flow("arr-stack", "qbittorrent", "10.244.1.212",
				withDst(&flowpb.Endpoint{Namespace: "niks3", PodName: "niks3-abc"}),
				withTCP(5751)),
			Pair{SrcNS: "arr-stack", SrcPod: "qbittorrent", DstKind: "pod", DstNS: "niks3", DstPod: "niks3-abc", DstIP: "10.244.1.212", Proto: "TCP", DstPort: 5751, Verdict: "FORWARDED"},
			true,
		},
		{
			"pod to world by label",
			flow("gitea", "gitea-1", "1.2.3.4", withDst(&flowpb.Endpoint{Labels: []string{"reserved:world"}}), withTCP(443)),
			Pair{SrcNS: "gitea", SrcPod: "gitea-1", DstKind: "world", DstIP: "1.2.3.4", Proto: "TCP", DstPort: 443, Verdict: "FORWARDED"},
			true,
		},
		{
			"pod to node by label",
			flow("monitoring", "grafana", "192.168.1.54", withDst(&flowpb.Endpoint{Labels: []string{"reserved:host"}}), withTCP(9100)),
			Pair{SrcNS: "monitoring", SrcPod: "grafana", DstKind: "host", DstIP: "192.168.1.54", Proto: "TCP", DstPort: 9100, Verdict: "FORWARDED"},
			true,
		},
		{
			"pod to world by ip fallback",
			flow("vaultwarden", "vw-1", "8.8.8.8", withTCP(443)),
			Pair{SrcNS: "vaultwarden", SrcPod: "vw-1", DstKind: "world", DstIP: "8.8.8.8", Proto: "TCP", DstPort: 443, Verdict: "FORWARDED"},
			true,
		},
		{
			"reply direction port is normalized",
			flow("niks3", "niks3-cnpg-cluster-1", "10.244.0.160",
				withDst(&flowpb.Endpoint{Namespace: "home-assistant", PodName: "home-assistant-app"}),
				withTCP(48434)),
			Pair{SrcNS: "niks3", SrcPod: "niks3-cnpg-cluster-1", DstKind: "pod", DstNS: "home-assistant", DstPod: "home-assistant-app", DstIP: "10.244.0.160", Proto: "TCP", DstPort: 0, Verdict: "FORWARDED"},
			true,
		},
		{
			"host source has no identity",
			flow("", "", "10.244.1.5", withTCP(80)),
			Pair{},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := FlowPair(tt.fl, podCIDR, nodeCIDR)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}

			if got != tt.want {
				t.Errorf("pair = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSplitCIDR(t *testing.T) {
	tests := []struct {
		name string
		cidr string
		base uint32
		bits int
		ok   bool
	}{
		{"default pod cidr", "10.244.0.0/16", 0x0af40000, 16, true},
		{"default node cidr", "192.168.1.0/24", 0xc0a80100, 24, true},
		{"all bits", "10.244.0.0/32", 0x0af40000, 32, true},
		{"no bits", "0.0.0.0/0", 0, 0, true},
		{"host bits set in base are kept", "10.244.1.1/16", 0x0af40101, 16, true},
		{"backslash typo", `10.244.0.0\16`, 0, 0, false},
		{"no slash", "10.244.0.0", 0, 0, false},
		{"bits over 32", "10.244.0.0/33", 0, 0, false},
		{"negative bits", "10.244.0.0/-1", 0, 0, false},
		{"junk bits tail", "10.244.0.0/16x", 0, 0, false},
		{"junk address tail", "1.2.3.4.5/16", 0, 0, false},
		{"empty", "", 0, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, bits, ok := splitCIDR(tt.cidr)
			if base != tt.base || bits != tt.bits || ok != tt.ok {
				t.Errorf("splitCIDR(%q) = %#x, %d, %v, want %#x, %d, %v", tt.cidr, base, bits, ok, tt.base, tt.bits, tt.ok)
			}
		})
	}
}

func TestParseIPv4(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want uint32
		ok   bool
	}{
		{"plain address", "1.2.3.4", 0x01020304, true},
		{"pod cidr base", "10.244.0.0", 0x0af40000, true},
		{"junk tail", "1.2.3.4.5", 0, false},
		{"trailing dot", "1.2.3.4.", 0, false},
		{"trailing letter", "1.2.3.4x", 0, false},
		{"octet over 255", "256.1.1.1", 0, false},
		{"too few octets", "1.2.3", 0, false},
		{"empty", "", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseIPv4(tt.in)
			if got != tt.want || ok != tt.ok {
				t.Errorf("parseIPv4(%q) = %#x, %v, want %#x, %v", tt.in, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestMask(t *testing.T) {
	tests := []struct {
		bits int
		want uint32
	}{
		{0, 0},
		{16, 0xffff0000},
		{32, 0xffffffff},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("bits/%d", tt.bits), func(t *testing.T) {
			if got := mask(tt.bits); got != tt.want {
				t.Errorf("mask(%d) = %#x, want %#x", tt.bits, got, tt.want)
			}
		})
	}
}

func TestServicePort(t *testing.T) {
	tests := []struct {
		name string
		port uint32
		want uint32
	}{
		{"service port kept", 5751, 5751},
		{"last service port", 32767, 32767},
		{"first ephemeral port", 32768, 0},
		{"high ephemeral port", 65535, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := servicePort(tt.port); got != tt.want {
				t.Errorf("servicePort(%d) = %d, want %d", tt.port, got, tt.want)
			}
		})
	}
}

func TestDNSRecord(t *testing.T) {
	fl := flow("niks3", "niks3-1", "10.244.1.2")
	fl.L7 = &flowpb.Layer7{Record: &flowpb.Layer7_Dns{Dns: &flowpb.DNS{
		Query: "api.github.com.",
		Ips:   []string{"140.82.121.6"},
	}}}

	ns, qname, ips, ok := DNSRecord(fl)
	if !ok || ns != "niks3" || qname != "api.github.com." || len(ips) != 1 || ips[0] != "140.82.121.6" {
		t.Errorf("DNSRecord = %q %q %v %v", ns, qname, ips, ok)
	}

	if _, _, _, ok := DNSRecord(flow("niks3", "niks3-1", "10.244.1.2")); ok {
		t.Error("non-DNS flow must not yield a record")
	}
}
