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
passwall.nodeV=nodes
passwall.nodeV.remarks='VMess D'
passwall.nodeV.type='Xray'
passwall.nodeV.protocol='vmess'
passwall.nodeV.address='203.0.113.8'
passwall.nodeV.port='443'
passwall.nodeV.uuid='123e4567-e89b-12d3-a456-426614174003'
passwall.nodeV.alter_id='0'
passwall.nodeV.security='auto'
passwall.nodeV.tls='0'
passwall.nodeV.transport='raw'
passwall.nodeV.tcp_guise='none'
passwall.nodeVW=nodes
passwall.nodeVW.remarks='VMess WS TLS'
passwall.nodeVW.type='Xray'
passwall.nodeVW.protocol='vmess'
passwall.nodeVW.address='203.0.113.9'
passwall.nodeVW.port='443'
passwall.nodeVW.uuid='123e4567-e89b-12d3-a456-426614174004'
passwall.nodeVW.alter_id='0'
passwall.nodeVW.security='aes-128-gcm'
passwall.nodeVW.tls='1'
passwall.nodeVW.tls_serverName='cdn.example.com'
passwall.nodeVW.utls='1'
passwall.nodeVW.fingerprint='chrome'
passwall.nodeVW.transport='ws'
passwall.nodeVW.ws_host='cdn.example.com'
passwall.nodeVW.ws_path='/emby'
passwall.nodeVS=nodes
passwall.nodeVS.remarks='VMess sing-box'
passwall.nodeVS.type='sing-box'
passwall.nodeVS.protocol='vmess'
passwall.nodeVS.address='203.0.113.10'
passwall.nodeVS.port='8443'
passwall.nodeVS.uuid='123e4567-e89b-12d3-a456-426614174005'
passwall.nodeVS.alter_id='0'
passwall.nodeVS.security='chacha20-poly1305'
passwall.nodeVS.tls='1'
passwall.nodeVS.tls_serverName='sb.example.com'
passwall.nodeVS.tls_allowInsecure='1'
passwall.nodeVS.transport='tcp'
passwall.nodeX=nodes
passwall.nodeX.remarks='Unsupported'
passwall.nodeX.type='Xray'
passwall.nodeX.protocol='shadowsocks'
passwall.nodeX.address='203.0.113.7'
passwall.nodeX.port='443'
`

func TestParseShowSupportedProtocols(t *testing.T) {
	nodes := ParseShow(sampleUCI)
	if len(nodes) != 7 {
		t.Fatalf("nodes = %d want 7: %+v", len(nodes), nodes)
	}
	want := map[string]struct {
		family string
		engine string
		ok     bool
	}{
		"nodeR":  {"VLESS Reality", "xray", true},
		"nodeH":  {"Hysteria2", "sing-box", true},
		"nodeT":  {"TUIC", "sing-box", true},
		"nodeV":  {"VMess", "xray", true},
		"nodeVW": {"VMess", "xray", true},
		"nodeVS": {"VMess", "sing-box", true},
		"nodeX":  {"", "", false},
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
	vw := Find(nodes, "nodeVW")
	if !vw.TLS || !vw.UTLS || vw.Transport != "ws" || vw.WSPath != "/emby" || vw.WSHost != "cdn.example.com" {
		t.Fatalf("VMess WS/TLS fields parsed incorrectly: %+v", vw)
	}
	vs := Find(nodes, "nodeVS")
	if !vs.TLS || !vs.TLSInsecure || vs.Transport != "raw" || vs.VMessSecurity != "chacha20-poly1305" {
		t.Fatalf("sing-box VMess fields parsed incorrectly: %+v", vs)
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

func TestBuildPlanVMess(t *testing.T) {
	nodes := ParseShow(sampleUCI)
	r := Find(nodes, "nodeR")
	h := Find(nodes, "nodeH")
	v := Find(nodes, "nodeV")
	vw := Find(nodes, "nodeVW")
	vs := Find(nodes, "nodeVS")

	// VMess + VMess on Xray nodes uses Xray.
	plan, err := BuildPlan(*v, *v, 10901, 10902)
	if err == nil {
		t.Fatalf("duplicate VMess node accepted")
	}
	v2 := *v
	v2.ID = "nodeV2"
	plan, err = BuildPlan(*v, v2, 10901, 10902)
	if err != nil {
		t.Fatalf("vmess+vmess plan: %v", err)
	}
	if plan.Engine != "xray" {
		t.Fatalf("vmess+vmess engine = %s want xray", plan.Engine)
	}
	cfg := string(plan.Config)
	for _, want := range []string{`"protocol": "vmess"`, `"alterId": 0`, `"security": "auto"`, `"network": "raw"`} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("xray vmess config missing %s:\n%s", want, cfg)
		}
	}

	// VMess Xray + VLESS Reality stays on Xray.
	plan, err = BuildPlan(*v, *r, 10901, 10902)
	if err != nil {
		t.Fatalf("vmess+vless plan: %v", err)
	}
	if plan.Engine != "xray" {
		t.Fatalf("vmess+vless engine = %s want xray", plan.Engine)
	}
	if !strings.Contains(string(plan.Config), `"protocol": "vmess"`) || !strings.Contains(string(plan.Config), `"protocol": "vless"`) {
		t.Fatalf("vmess+vless config missing outbound")
	}

	// VMess WS/TLS on Xray emits TLS and WebSocket settings.
	plan, err = BuildPlan(*vw, *r, 10901, 10902)
	if err != nil {
		t.Fatalf("vmess ws tls+vless plan: %v", err)
	}
	cfg = string(plan.Config)
	for _, want := range []string{
		`"security": "tls"`, `"serverName": "cdn.example.com"`, `"fingerprint": "chrome"`,
		`"wsSettings"`, `"path": "/emby"`, `"host": "cdn.example.com"`, `"security": "aes-128-gcm"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("xray vmess ws/tls config missing %s:\n%s", want, cfg)
		}
	}

	// VMess Xray + Hysteria2 must use sing-box; VMess outbound also works there.
	plan, err = BuildPlan(*vw, *h, 10901, 10902)
	if err != nil {
		t.Fatalf("vmess+hy2 plan: %v", err)
	}
	if plan.Engine != "sing-box" {
		t.Fatalf("vmess+hy2 engine = %s want sing-box", plan.Engine)
	}
	cfg = string(plan.Config)
	for _, want := range []string{
		`"type": "vmess"`, `"security": "aes-128-gcm"`, `"alter_id": 0`,
		`"transport"`, `"type": "ws"`, `"path": "/emby"`, `"Host": "cdn.example.com"`,
		`"utls"`, `"fingerprint": "chrome"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("sing-box vmess config missing %s:\n%s", want, cfg)
		}
	}

	// A sing-box type VMess node keeps the pair on sing-box and preserves TLS flags.
	plan, err = BuildPlan(*vs, *h, 10901, 10902)
	if err != nil {
		t.Fatalf("sing-box vmess+hy2 plan: %v", err)
	}
	if plan.Engine != "sing-box" {
		t.Fatalf("sing-box vmess+hy2 engine = %s", plan.Engine)
	}
	cfg = string(plan.Config)
	for _, want := range []string{
		`"type": "vmess"`, `"security": "chacha20-poly1305"`, `"insecure": true`, `"server_name": "sb.example.com"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("sing-box vmess TLS config missing %s:\n%s", want, cfg)
		}
	}

	// VMess sing-box node mixed with Xray VMess must also use sing-box.
	plan, err = BuildPlan(*v, *vs, 10901, 10902)
	if err != nil {
		t.Fatalf("vmess xray + vmess sing-box plan: %v", err)
	}
	if plan.Engine != "sing-box" {
		t.Fatalf("mixed-engine vmess plan = %s want sing-box", plan.Engine)
	}
	if !strings.Contains(string(plan.Config), `"type": "vmess"`) {
		t.Fatalf("mixed-engine vmess config missing vmess outbound")
	}
}

func TestVMessUnsupportedVariants(t *testing.T) {
	const uci = `passwall.badKcp=nodes
passwall.badKcp.type='Xray'
passwall.badKcp.protocol='vmess'
passwall.badKcp.address='203.0.113.20'
passwall.badKcp.port='443'
passwall.badKcp.uuid='123e4567-e89b-12d3-a456-426614174010'
passwall.badKcp.transport='mkcp'
passwall.badKcp.security='auto'
passwall.badSec=nodes
passwall.badSec.type='Xray'
passwall.badSec.protocol='vmess'
passwall.badSec.address='203.0.113.21'
passwall.badSec.port='443'
passwall.badSec.uuid='123e4567-e89b-12d3-a456-426614174011'
passwall.badSec.transport='raw'
passwall.badSec.security='rc4'
passwall.badGuise=nodes
passwall.badGuise.type='Xray'
passwall.badGuise.protocol='vmess'
passwall.badGuise.address='203.0.113.22'
passwall.badGuise.port='443'
passwall.badGuise.uuid='123e4567-e89b-12d3-a456-426614174012'
passwall.badGuise.transport='raw'
passwall.badGuise.tcp_guise='http'
passwall.badGuise.security='auto'
passwall.badReality=nodes
passwall.badReality.type='Xray'
passwall.badReality.protocol='vmess'
passwall.badReality.address='203.0.113.23'
passwall.badReality.port='443'
passwall.badReality.uuid='123e4567-e89b-12d3-a456-426614174013'
passwall.badReality.transport='raw'
passwall.badReality.security='auto'
passwall.badReality.tls='1'
passwall.badReality.reality='1'
passwall.badUUID=nodes
passwall.badUUID.type='Xray'
passwall.badUUID.protocol='vmess'
passwall.badUUID.address='203.0.113.24'
passwall.badUUID.port='443'
passwall.badUUID.transport='raw'
passwall.badUUID.security='auto'
passwall.minimal=nodes
passwall.minimal.type='Xray'
passwall.minimal.protocol='vmess'
passwall.minimal.address='203.0.113.25'
passwall.minimal.port='443'
passwall.minimal.uuid='123e4567-e89b-12d3-a456-426614174014'
`
	nodes := ParseShow(uci)
	for _, id := range []string{"badKcp", "badSec", "badGuise", "badReality", "badUUID"} {
		n := Find(nodes, id)
		if n == nil || n.Supported || n.Reason == "" {
			t.Fatalf("%s should be unsupported with a reason: %+v", id, n)
		}
	}
	m := Find(nodes, "minimal")
	if m == nil || !m.Supported || m.Transport != "raw" || m.VMessSecurity != "auto" || m.VMessAlterID != 0 {
		t.Fatalf("minimal VMess defaults parsed incorrectly: %+v", m)
	}
}

func TestBuildPoolOneToFourAndRejectInvalid(t *testing.T) {
	nodes := ParseShow(sampleUCI)
	r := Find(nodes, "nodeR")
	h := Find(nodes, "nodeH")
	tc := Find(nodes, "nodeT")
	vm := Find(nodes, "nodeV")
	// 1 exit: minimal pool.
	one, err := BuildPool([]Node{*r}, []int{10901})
	if err != nil || one.Engine != "xray" || len(one.SocksPorts) != 1 || one.SocksPorts[0] != 10901 {
		t.Fatalf("one-exit pool: %+v err=%v", one, err)
	}
	// 4 mixed exits: any non-Xray member switches the whole pool to sing-box.
	four, err := BuildPool([]Node{*r, *vm, *h, *tc}, []int{10901, 10902, 10903, 10904})
	if err != nil {
		t.Fatalf("four-exit pool: %v", err)
	}
	if four.Engine != "sing-box" || len(four.SocksPorts) != 4 {
		t.Fatalf("four-exit plan = %+v", four)
	}
	txt := string(four.Config)
	for _, want := range []string{"10901", "10902", "10903", "10904", "hysteria2", "tuic", "vmess"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("four-exit config missing %q", want)
		}
	}
	// 4 pure xray exits stay on xray.
	vm2 := *vm
	vm2.ID = "nodeV2"
	r2 := *r
	r2.ID = "nodeR2"
	x4, err := BuildPool([]Node{*r, r2, *vm, vm2}, []int{10901, 10902, 10903, 10904})
	if err != nil || x4.Engine != "xray" {
		t.Fatalf("xray 4 pool: %+v err=%v", x4, err)
	}
	if _, err := BuildPool([]Node{*r, *vm, *h, *tc, *r}, []int{10901, 10902, 10903, 10904, 10905}); err == nil {
		t.Fatal("more than 4 exits accepted")
	}
	if _, err := BuildPool([]Node{*r, *r}, []int{10901, 10902}); err == nil {
		t.Fatal("duplicate node accepted")
	}
	if _, err := BuildPool([]Node{*r, *h}, []int{10901}); err == nil {
		t.Fatal("port count mismatch accepted")
	}
}
