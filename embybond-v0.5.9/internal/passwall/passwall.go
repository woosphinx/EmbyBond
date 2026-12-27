// Package passwall turns existing PassWall UCI nodes into dedicated EmbyBond
// exit configurations. It never modifies PassWall itself and never returns
// credentials through the admin API.
package passwall

import (
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
)

type Node struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Protocol  string `json:"protocol"`
	Reality   bool   `json:"reality"`
	Family    string `json:"family"`
	Engine    string `json:"engine"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`

	Address         string
	Port            int
	UUID            string
	Flow            string
	ServerName      string
	PublicKey       string
	ShortID         string
	Fingerprint     string
	Password        string
	UpMbps          int
	DownMbps        int
	TLS             bool
	TLSInsecure     bool
	UTLS            bool
	VMessAlterID    int
	VMessSecurity   string
	Transport       string
	TCPGuise        string
	WSPath          string
	WSHost          string
	GRPCServiceName string
	GRPCMultiMode   bool
	HTTPUpgradePath string
	HTTPUpgradeHost string
	TUICALPN        string
	TUICCongestion  string
	TUICUDPRelay    string
	Hy2ObfsType     string
	Hy2ObfsPassword string
}

func unquote(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		v = v[1 : len(v)-1]
		v = strings.ReplaceAll(v, `'\''`, `'`)
	} else if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = v[1 : len(v)-1]
	}
	return v
}

// ParseShow parses the output of `uci show passwall`.
func ParseShow(out string) []Node {
	sections := map[string]map[string]string{}
	var order []string
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "passwall.") {
			continue
		}
		rest := strings.TrimPrefix(line, "passwall.")
		left, right, ok := strings.Cut(rest, "=")
		if !ok {
			continue
		}
		if right == "nodes" {
			if _, exists := sections[left]; !exists {
				order = append(order, left)
				sections[left] = map[string]string{}
			}
			continue
		}
		sec, key, found := strings.Cut(left, ".")
		if !found {
			continue
		}
		if sections[sec] == nil {
			sections[sec] = map[string]string{}
		}
		sections[sec][key] = unquote(right)
	}
	var nodes []Node
	for _, id := range order {
		m := sections[id]
		if len(m) == 0 {
			continue
		}
		n := Node{
			ID:          id,
			Name:        strings.TrimSpace(m["remarks"]),
			Type:        m["type"],
			Protocol:    m["protocol"],
			Reality:     m["reality"] == "1",
			Address:     m["address"],
			UUID:        m["uuid"],
			Flow:        m["flow"],
			ServerName:  m["tls_serverName"],
			PublicKey:   m["reality_publicKey"],
			ShortID:     m["reality_shortId"],
			Fingerprint: m["fingerprint"],
			TLS:         m["tls"] == "1",
			TLSInsecure: m["tls_allowInsecure"] == "1",
			UTLS:        m["utls"] == "1",
		}
		if n.Name == "" {
			n.Name = id
		}
		n.Port, _ = strconv.Atoi(m["port"])
		switch {
		case strings.EqualFold(n.Type, "Xray") && strings.EqualFold(n.Protocol, "vless") && n.Reality:
			n.Family = "VLESS Reality"
			n.Engine = "xray"
		case strings.EqualFold(n.Type, "Xray") && strings.EqualFold(n.Protocol, "vmess"):
			n.Family = "VMess"
			n.Engine = "xray"
		case strings.EqualFold(n.Type, "sing-box") && strings.EqualFold(n.Protocol, "vmess"):
			n.Family = "VMess"
			n.Engine = "sing-box"
		case strings.EqualFold(n.Type, "sing-box") && strings.EqualFold(n.Protocol, "hysteria2"):
			n.Family = "Hysteria2"
			n.Engine = "sing-box"
		case strings.EqualFold(n.Type, "sing-box") && strings.EqualFold(n.Protocol, "tuic"):
			n.Family = "TUIC"
			n.Engine = "sing-box"
		default:
			if n.Type == "" && n.Protocol == "" {
				continue
			}
			n.Family = strings.TrimSpace(strings.ToUpper(n.Type + " " + n.Protocol))
			n.Reason = "暂不支持该节点协议"
		}
		switch n.Family {
		case "VLESS Reality":
			if n.Fingerprint == "" {
				n.Fingerprint = "chrome"
			}
			if n.Flow == "" {
				n.Flow = "xtls-rprx-vision"
			}
			n.Supported = n.Address != "" && n.Port > 0 && n.Port <= 65535 && n.UUID != "" && n.ServerName != "" && n.PublicKey != ""
			if !n.Supported {
				n.Reason = "节点缺少 Reality 必需字段"
			}
		case "VMess":
			n.VMessSecurity = strings.ToLower(strings.TrimSpace(m["security"]))
			if n.VMessSecurity == "" {
				n.VMessSecurity = "auto"
			}
			if n.VMessAlterID, _ = strconv.Atoi(strings.TrimSpace(m["alter_id"])); n.VMessAlterID < 0 {
				n.VMessAlterID = 0
			}
			n.Transport = normalizeVMessTransport(m["transport"])
			n.TCPGuise = strings.ToLower(strings.TrimSpace(m["tcp_guise"]))
			n.WSPath = m["ws_path"]
			n.WSHost = m["ws_host"]
			n.GRPCServiceName = m["grpc_serviceName"]
			n.GRPCMultiMode = m["grpc_mode"] == "multi"
			n.HTTPUpgradePath = m["httpupgrade_path"]
			n.HTTPUpgradeHost = m["httpupgrade_host"]
			switch {
			case n.Address == "" || n.Port <= 0 || n.Port > 65535 || n.UUID == "":
				n.Supported = false
				n.Reason = "节点缺少 VMess 必需字段"
			case n.Reality:
				n.Supported = false
				n.Reason = "VMess 节点暂不支持 Reality"
			case n.TCPGuise != "" && n.TCPGuise != "none":
				n.Supported = false
				n.Reason = "VMess 节点暂不支持 TCP 伪装类型 " + n.TCPGuise
			case n.Transport != "raw" && n.Transport != "ws" && n.Transport != "grpc" && n.Transport != "httpupgrade":
				n.Supported = false
				n.Reason = "VMess 节点暂不支持传输方式 " + n.Transport
			case !validVMessSecurity(n.VMessSecurity):
				n.Supported = false
				n.Reason = "VMess 节点加密方式不受支持：" + n.VMessSecurity
			default:
				n.Supported = true
			}
		case "Hysteria2":
			n.Password = m["hysteria2_auth_password"]
			n.UpMbps, _ = strconv.Atoi(m["hysteria2_up_mbps"])
			n.DownMbps, _ = strconv.Atoi(m["hysteria2_down_mbps"])
			n.Hy2ObfsType = m["hysteria2_obfs_type"]
			n.Hy2ObfsPassword = m["hysteria2_obfs_password"]
			n.Supported = n.Address != "" && n.Port > 0 && n.Port <= 65535 && n.ServerName != ""
			if !n.Supported {
				n.Reason = "节点缺少 Hysteria2 必需字段"
			}
		case "TUIC":
			n.Password = m["password"]
			n.TUICALPN = m["tuic_alpn"]
			if n.TUICALPN == "" || n.TUICALPN == "default" {
				n.TUICALPN = "h3"
			}
			n.TUICCongestion = m["tuic_congestion_control"]
			if n.TUICCongestion == "" {
				n.TUICCongestion = "bbr"
			}
			n.TUICUDPRelay = m["tuic_udp_relay_mode"]
			if n.TUICUDPRelay == "" {
				n.TUICUDPRelay = "native"
			}
			n.Supported = n.Address != "" && n.Port > 0 && n.Port <= 65535 && n.ServerName != "" && n.UUID != "" && n.Password != ""
			if !n.Supported {
				n.Reason = "节点缺少 TUIC 必需字段"
			}
		}
		nodes = append(nodes, n)
	}
	return nodes
}

func normalizeVMessTransport(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "tcp", "raw":
		return "raw"
	default:
		return strings.ToLower(strings.TrimSpace(v))
	}
}

func validVMessSecurity(v string) bool {
	switch v {
	case "auto", "none", "zero", "aes-128-gcm", "chacha20-poly1305":
		return true
	default:
		return false
	}
}

func transportPath(v string) string {
	if strings.TrimSpace(v) == "" {
		return "/"
	}
	return v
}

func Find(nodes []Node, id string) *Node {
	for i := range nodes {
		if nodes[i].ID == id {
			return &nodes[i]
		}
	}
	return nil
}

type PoolPlan struct {
	Engine     string
	Nodes      []Node
	SocksPorts []int
	Config     []byte
}

func poolSuffix(i int) string {
	return string(rune('A' + i))
}

// BuildPool generates a standalone exit configuration for 1..4 PassWall nodes
// in user priority order. Xray is used only when every selected node uses the
// Xray engine; otherwise sing-box handles the whole pool.
func BuildPool(nodes []Node, ports []int) (*PoolPlan, error) {
	if len(nodes) < 1 || len(nodes) > 4 {
		return nil, fmt.Errorf("需要 1 到 4 条线路")
	}
	if len(ports) != len(nodes) {
		return nil, fmt.Errorf("内部 SOCKS 端口数量不匹配")
	}
	seenID := map[string]bool{}
	seenPort := map[int]bool{}
	allXray := true
	for i, n := range nodes {
		if n.ID == "" {
			return nil, fmt.Errorf("请选择第 %d 条线路", i+1)
		}
		if seenID[n.ID] {
			return nil, fmt.Errorf("线路不能重复选择同一个节点")
		}
		seenID[n.ID] = true
		if !n.Supported {
			return nil, fmt.Errorf("线路 %s 节点不可用：%s", poolSuffix(i), n.Reason)
		}
		p := ports[i]
		if p < 1 || p > 65535 || seenPort[p] {
			return nil, fmt.Errorf("内部 SOCKS 端口无效")
		}
		seenPort[p] = true
		if n.Engine != "xray" {
			allXray = false
		}
	}
	engine := "sing-box"
	if allXray {
		engine = "xray"
	}
	plan := &PoolPlan{Engine: engine, Nodes: append([]Node(nil), nodes...), SocksPorts: append([]int(nil), ports...)}
	var cfg any
	var err error
	if engine == "xray" {
		cfg, err = buildXrayPool(plan)
	} else {
		cfg, err = buildSingboxPool(plan)
	}
	if err != nil {
		return nil, err
	}
	plan.Config, err = json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	plan.Config = append(plan.Config, '\n')
	return plan, nil
}

type PairPlan struct {
	Engine     string
	Nodes      [2]Node
	SocksPorts [2]int
	Config     []byte
}

// BuildPlan preserves the historical two-node API used by existing tests and
// callers; new code should use BuildPool.
func BuildPlan(a, b Node, socksA, socksB int) (*PairPlan, error) {
	pp, err := BuildPool([]Node{a, b}, []int{socksA, socksB})
	if err != nil {
		return nil, err
	}
	return &PairPlan{
		Engine: pp.Engine, Nodes: [2]Node{a, b}, SocksPorts: [2]int{socksA, socksB}, Config: pp.Config,
	}, nil
}

func buildXrayPool(plan *PoolPlan) (any, error) {
	inbounds := make([]any, 0, len(plan.Nodes))
	outbounds := make([]any, 0, len(plan.Nodes)+1)
	rules := make([]any, 0, len(plan.Nodes))
	inbound := func(tag string, port int) map[string]any {
		return map[string]any{
			"tag": tag, "listen": "127.0.0.1", "port": port, "protocol": "socks",
			"settings": map[string]any{"auth": "noauth", "udp": false},
			"sniffing": map[string]any{"enabled": true, "destOverride": []string{"http", "tls", "quic"}, "routeOnly": true},
		}
	}
	for i, n := range plan.Nodes {
		suf := poolSuffix(i)
		out, err := xrayOutbound(n, "out-"+suf)
		if err != nil {
			return nil, err
		}
		inbounds = append(inbounds, inbound("in-"+suf, plan.SocksPorts[i]))
		outbounds = append(outbounds, out)
		rules = append(rules, map[string]any{"type": "field", "inboundTag": []string{"in-" + suf}, "outboundTag": "out-" + suf})
	}
	outbounds = append(outbounds, map[string]any{"tag": "direct", "protocol": "freedom", "settings": map[string]any{}})
	return map[string]any{
		"log":       map[string]any{"loglevel": "warning"},
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"routing": map[string]any{
			"domainStrategy": "AsIs",
			"rules":          rules,
		},
	}, nil
}

func xrayOutbound(n Node, tag string) (map[string]any, error) {
	if n.Engine != "xray" {
		return nil, fmt.Errorf("Xray 引擎不支持节点引擎 %s", n.Engine)
	}
	if net.ParseIP(n.Address) == nil && strings.ContainsAny(n.Address, " \t\r\n/") {
		return nil, fmt.Errorf("节点地址无效")
	}
	switch n.Family {
	case "VLESS Reality":
		return map[string]any{
			"tag":      tag,
			"protocol": "vless",
			"settings": map[string]any{
				"vnext": []any{map[string]any{
					"address": n.Address,
					"port":    n.Port,
					"users": []any{map[string]any{
						"id": n.UUID, "encryption": "none", "flow": n.Flow,
					}},
				}},
			},
			"streamSettings": map[string]any{
				"network":  "raw",
				"security": "reality",
				"realitySettings": map[string]any{
					"serverName":  n.ServerName,
					"fingerprint": n.Fingerprint,
					"publicKey":   n.PublicKey,
					"shortId":     n.ShortID,
					"spiderX":     "/",
				},
				"sockopt": map[string]any{"domainStrategy": "UseIP"},
			},
			"mux": map[string]any{"enabled": false},
		}, nil
	case "VMess":
		return xrayVMessOutbound(n, tag)
	default:
		return nil, fmt.Errorf("Xray 引擎不支持节点协议 %s", n.Family)
	}
}

func xrayVMessOutbound(n Node, tag string) (map[string]any, error) {
	stream := map[string]any{
		"network":  n.Transport,
		"security": "none",
		"sockopt":  map[string]any{"domainStrategy": "UseIP"},
	}
	if n.TLS {
		tlsSettings := map[string]any{}
		if n.ServerName != "" {
			tlsSettings["serverName"] = n.ServerName
		}
		if n.TLSInsecure {
			tlsSettings["allowInsecure"] = true
		}
		if n.UTLS && n.Fingerprint != "" {
			tlsSettings["fingerprint"] = n.Fingerprint
		}
		stream["security"] = "tls"
		stream["tlsSettings"] = tlsSettings
	}
	switch n.Transport {
	case "raw":
	case "ws":
		ws := map[string]any{"path": transportPath(n.WSPath)}
		if n.WSHost != "" {
			ws["host"] = n.WSHost
		}
		stream["wsSettings"] = ws
	case "grpc":
		grpc := map[string]any{}
		if n.GRPCServiceName != "" {
			grpc["serviceName"] = n.GRPCServiceName
		}
		if n.GRPCMultiMode {
			grpc["multiMode"] = true
		}
		stream["grpcSettings"] = grpc
	case "httpupgrade":
		hu := map[string]any{"path": transportPath(n.HTTPUpgradePath)}
		if n.HTTPUpgradeHost != "" {
			hu["host"] = n.HTTPUpgradeHost
		}
		stream["httpupgradeSettings"] = hu
	default:
		return nil, fmt.Errorf("Xray 引擎不支持 VMess 传输方式 %s", n.Transport)
	}
	return map[string]any{
		"tag":      tag,
		"protocol": "vmess",
		"settings": map[string]any{
			"vnext": []any{map[string]any{
				"address": n.Address,
				"port":    n.Port,
				"users": []any{map[string]any{
					"id": n.UUID, "alterId": n.VMessAlterID, "security": n.VMessSecurity,
				}},
			}},
		},
		"streamSettings": stream,
		"mux":            map[string]any{"enabled": false},
	}, nil
}

func singboxOutbound(n Node, tag string) (map[string]any, error) {
	tls := map[string]any{
		"enabled":     true,
		"server_name": n.ServerName,
	}
	if n.TLSInsecure {
		tls["insecure"] = true
	}
	switch n.Family {
	case "VMess":
		out := map[string]any{
			"type": "vmess", "tag": tag,
			"server": n.Address, "server_port": n.Port,
			"uuid": n.UUID, "security": n.VMessSecurity, "alter_id": n.VMessAlterID,
		}
		if n.TLS {
			vtls := map[string]any{"enabled": true}
			if n.ServerName != "" {
				vtls["server_name"] = n.ServerName
			}
			if n.TLSInsecure {
				vtls["insecure"] = true
			}
			if n.UTLS && n.Fingerprint != "" {
				vtls["utls"] = map[string]any{"enabled": true, "fingerprint": n.Fingerprint}
			}
			out["tls"] = vtls
		}
		switch n.Transport {
		case "raw":
		case "ws":
			tr := map[string]any{"type": "ws", "path": transportPath(n.WSPath)}
			if n.WSHost != "" {
				tr["headers"] = map[string]any{"Host": n.WSHost}
			}
			out["transport"] = tr
		case "grpc":
			tr := map[string]any{"type": "grpc"}
			if n.GRPCServiceName != "" {
				tr["service_name"] = n.GRPCServiceName
			}
			out["transport"] = tr
		case "httpupgrade":
			tr := map[string]any{"type": "httpupgrade", "path": transportPath(n.HTTPUpgradePath)}
			if n.HTTPUpgradeHost != "" {
				tr["host"] = n.HTTPUpgradeHost
			}
			out["transport"] = tr
		default:
			return nil, fmt.Errorf("sing-box 不支持 VMess 传输方式 %s", n.Transport)
		}
		return out, nil
	case "Hysteria2":
		out := map[string]any{
			"type": "hysteria2", "tag": tag,
			"server": n.Address, "server_port": n.Port,
			"password": n.Password, "tls": tls,
		}
		if n.UpMbps > 0 {
			out["up_mbps"] = n.UpMbps
		}
		if n.DownMbps > 0 {
			out["down_mbps"] = n.DownMbps
		}
		if n.Hy2ObfsType != "" {
			obfs := map[string]any{"type": n.Hy2ObfsType}
			if n.Hy2ObfsPassword != "" {
				obfs["password"] = n.Hy2ObfsPassword
			}
			out["obfs"] = obfs
		}
		return out, nil
	case "TUIC":
		alpn := []string{}
		for _, part := range strings.Split(n.TUICALPN, ",") {
			if p := strings.TrimSpace(part); p != "" {
				alpn = append(alpn, p)
			}
		}
		if len(alpn) == 0 {
			alpn = []string{"h3"}
		}
		tls["alpn"] = alpn
		return map[string]any{
			"type": "tuic", "tag": tag,
			"server": n.Address, "server_port": n.Port,
			"uuid": n.UUID, "password": n.Password,
			"congestion_control": n.TUICCongestion,
			"udp_relay_mode":     n.TUICUDPRelay,
			"tls":                tls,
		}, nil
	case "VLESS Reality":
		tls["utls"] = map[string]any{"enabled": true, "fingerprint": n.Fingerprint}
		tls["reality"] = map[string]any{
			"enabled": true, "public_key": n.PublicKey, "short_id": n.ShortID,
		}
		return map[string]any{
			"type": "vless", "tag": tag,
			"server": n.Address, "server_port": n.Port,
			"uuid": n.UUID, "flow": n.Flow, "tls": tls,
		}, nil
	default:
		return nil, fmt.Errorf("sing-box 不支持节点协议 %s", n.Family)
	}
}

func buildSingboxPool(plan *PoolPlan) (any, error) {
	inbounds := make([]any, 0, len(plan.Nodes))
	outbounds := make([]any, 0, len(plan.Nodes)+1)
	rules := make([]any, 0, len(plan.Nodes))
	inbound := func(tag string, port int) map[string]any {
		return map[string]any{
			"type": "socks", "tag": tag, "listen": "127.0.0.1", "listen_port": port,
		}
	}
	for i, n := range plan.Nodes {
		suf := poolSuffix(i)
		out, err := singboxOutbound(n, "out-"+suf)
		if err != nil {
			return nil, err
		}
		inbounds = append(inbounds, inbound("in-"+suf, plan.SocksPorts[i]))
		outbounds = append(outbounds, out)
		rules = append(rules, map[string]any{"inbound": []string{"in-" + suf}, "outbound": "out-" + suf})
	}
	outbounds = append(outbounds, map[string]any{"type": "direct", "tag": "direct"})
	return map[string]any{
		"log":       map[string]any{"level": "warn"},
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"route": map[string]any{
			"rules": rules,
			"final": "direct",
		},
	}, nil
}
