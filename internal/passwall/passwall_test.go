package passwall

import (
	"encoding/json"
	"strings"
	"testing"
)

const sampleUCI = `passwall.nodeR=nodes
passwall.nodeR.remarks='Reality A'
passwall.nodeR.type='Xray'
passwall.nodeR.protocol='vless'
passwall.nodeR.reality='1'
passwall.nodeR.address='198.51.100.10'
passwall.nodeR.port='443'
passwall.nodeR.uuid='123e4567-e89b-12d3-a456-426614174000'
passwall.nodeR.flow='xtls-rprx-vision'
passwall.nodeR.tls_serverName='www.example.com'
passwall.nodeR.reality_publicKey='AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
passwall.nodeR.reality_shortId='abcd1234'
passwall.nodeR.fingerprint='chrome'
passwall.nodeH=nodes
passwall.nodeH.remarks='Hy2 B'
passwall.nodeH.type='sing-box'
passwall.nodeH.protocol='hysteria2'
passwall.nodeH.address='203.0.113.5'
passwall.nodeH.port='8443'
passwall.nodeH.tls_serverName='www.example.com'
passwall.nodeH.hysteria2_auth_password='FIXTURE_HY2_PASSWORD'
passwall.nodeH.hysteria2_up_mbps='50'
passwall.nodeH.hysteria2_down_mbps='200'
passwall.nodeT=nodes
passwall.nodeT.remarks='TUIC C'
passwall.nodeT.type='sing-box'
passwall.nodeT.protocol='tuic'
passwall.nodeT.address='203.0.113.6'
passwall.nodeT.port='8444'
passwall.nodeT.tls_serverName='www.example.com'
passwall.nodeT.uuid='123e4567-e89b-12d3-a456-426614174002'
passwall.nodeT.password='FIXTURE_TUIC_PASSWORD'
passwall.nodeT.tuic_alpn='h3'
passwall.nodeT.tuic_congestion_control='bbr'
passwall.nodeT.tuic_udp_relay_mode='native'
passwall.nodeX=nodes
passwall.nodeX.remarks='Unsupported'
passwall.nodeX.type='Xray'
passwall.nodeX.protocol='shadowsocks'
passwall.nodeX.address='203.0.113.7'
passwall.nodeX.port='443'
`

func TestParseShowSupportedProtocols(t *testing.T) {
	nodes := ParseShow(sampleUCI)
	if len(nodes) != 4 {
		t.Fatalf("nodes = %d want 4: %+v", len(nodes), nodes)
	}
	want := map[string]struct {
		family string
		engine string
		ok     bool
	}{
		"nodeR": {"VLESS Reality", "xray", true},
		"nodeH": {"Hysteria2", "sing-box", true},
		"nodeT": {"TUIC", "sing-box", true},
		"nodeX": {"", "", false},
	}
	for id, w := range want {
		n := Find(nodes, id)
		if n == nil {
			t.Fatalf("missing node %s", id)
		}
		if w.ok {
			if !n.Supported || n.Family != w.family || n.Engine != w.engine {
				t.Fatalf("%s parsed as %+v", id, n)
			}
		} else if n.Supported {
			t.Fatalf("unsupported node marked supported: %+v", n)
		}
	}
}

func TestBuildPlanMixedProtocolsAndXray(t *testing.T) {
	nodes := ParseShow(sampleUCI)
	r := Find(nodes, "nodeR")
	h := Find(nodes, "nodeH")
	tc := Find(nodes, "nodeT")

	// Mixed Reality + Hysteria2 must use sing-box and include both outbounds.
	plan, err := BuildPlan(*r, *h, 10901, 10902)
	if err != nil {
		t.Fatalf("mixed plan: %v", err)
	}
	if plan.Engine != "sing-box" {
		t.Fatalf("mixed engine = %s want sing-box", plan.Engine)
	}
	var sb map[string]any
	if err := json.Unmarshal(plan.Config, &sb); err != nil {
		t.Fatalf("mixed config not JSON: %v", err)
	}
	if !strings.Contains(string(plan.Config), `"vless"`) || !strings.Contains(string(plan.Config), `"hysteria2"`) {
		t.Fatalf("mixed config missing outbound types")
	}
	if !strings.Contains(string(plan.Config), "10901") || !strings.Contains(string(plan.Config), "10902") {
		t.Fatalf("mixed config missing socks listen ports")
	}
	if strings.Contains(string(plan.Config), "FIXTURE_HY2_PASSWORD") == false {
		t.Fatalf("hysteria2 credential not placed in generated config (test expects it only in memory plan)")
	}

	// Hysteria2 + TUIC both sing-box.
	if _, err := BuildPlan(*h, *tc, 10901, 10902); err != nil {
		t.Fatalf("hy2+tuic plan: %v", err)
	}

	// Two Reality nodes use xray.
	second := *r
	second.ID = "nodeR2"
	planX, err := BuildPlan(*r, second, 10901, 10902)
	if err != nil {
		t.Fatalf("xray plan: %v", err)
	}
	if planX.Engine != "xray" {
		t.Fatalf("xray engine = %s", planX.Engine)
	}
	if !strings.Contains(string(planX.Config), `"socks"`) || !strings.Contains(string(planX.Config), `"vless"`) {
		t.Fatalf("xray config missing socks/vless")
	}

	if _, err := BuildPlan(*r, *r, 10901, 10902); err == nil {
		t.Fatalf("same node accepted")
	}
	if _, err := BuildPlan(*r, *Find(nodes, "nodeX"), 10901, 10902); err == nil {
		t.Fatalf("unsupported node accepted")
	}
	if _, err := BuildPlan(*r, *h, 10901, 10901); err == nil {
		t.Fatalf("duplicate socks ports accepted")
	}
}
