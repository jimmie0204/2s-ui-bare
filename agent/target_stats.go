package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// targetSampleKey 以入站 + 目标归组：节点侧拿不到用户名（clash api 的
// connections 快照不序列化 user），一个入站通常只承载一个客户端，中心面板
// 按「入站 -> 归属客户端」归因。
type targetSampleKey struct {
	Inbound string `json:"inbound"`
	Target  string `json:"target"`
}

type targetSampleValue struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

// 连接累计字节的基线：同一连接的 upload/download 在快照里是单调递增的，
// 只有跨快照的差值才是这一分钟的新增流量。
type connBaseline struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

// targetKeyLabel 提取归一化的目标域名（或回落到按 /24、/48 聚合的 IP），
// 与面板本机 core/tracker_stats.go 的 ExtractTarget 规则保持一致。
func targetKeyLabel(domain string, destIP string, destPort string) string {
	target := strings.TrimSpace(domain)
	if target == "" {
		target = strings.TrimSpace(destIP)
	}
	if target == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(target); err == nil {
		target = host
	}
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" {
		return ""
	}
	// 已经是域名
	if net.ParseIP(target) == nil {
		return target
	}
	ip := net.ParseIP(target)
	if ip == nil {
		return target
	}
	if ip4 := ip.To4(); ip4 != nil {
		return net.IPv4(ip4[0], ip4[1], ip4[2], 0).String() + "/24"
	}
	masked := make(net.IP, net.IPv6len)
	copy(masked, ip.To16())
	for i := 6; i < net.IPv6len; i++ {
		masked[i] = 0
	}
	return masked.String() + "/48"
}

var ipv4PortSuffix = regexp.MustCompile(`^(\d+\.\d+\.\d+\.\d+):\d+$`)

// splitHostPortIP 从 "1.2.3.4:5678" 形态里取 IP；IPv6 由 url/ParseIP 直接处理。
func splitHostPortIP(s string) string {
	s = strings.TrimSpace(s)
	if m := ipv4PortSuffix.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return s
}

// targetStatsSampler 周期性抓取 sing-box clash_api 的 /connections 快照，
// 把每个连接相对上一次快照的字节增量累计到 (inbound, target) 桶里。
type targetStatsSampler struct {
	opts AgentOptions

	mu        sync.Mutex
	baselines map[string]connBaseline // key: connection id (uuid string)
	acc       map[targetSampleKey]*targetSampleValue
	lastError error
	lastAt    time.Time

	client *http.Client
}

func newTargetStatsSampler(opts AgentOptions) *targetStatsSampler {
	return &targetStatsSampler{
		opts:      opts,
		baselines: map[string]connBaseline{},
		acc:       map[targetSampleKey]*targetSampleValue{},
		client:    &http.Client{Timeout: 4 * time.Second},
	}
}

type clashConnSnapshot struct {
	Metadata struct {
		Network       string `json:"network"`
		Inbound       string `json:"type"` // "hysteria2/xxx" 形态，见下
		DestinationIP string `json:"destinationIP"`
		Host          string `json:"host"`
	} `json:"metadata"`
	Upload   int64    `json:"upload"`
	Download int64    `json:"download"`
	ID       string   `json:"id"`
	Chains   []string `json:"chains"`
}

type clashConnections struct {
	DownloadTotal int64               `json:"downloadTotal"`
	UploadTotal   int64               `json:"uploadTotal"`
	Connections   []clashConnSnapshot `json:"connections"`
}

// sampleOnce 抓一次快照并累计增量。连接消失（已关闭）时按快照余额结清，
// 与节点流量采集的 baseline 重置逻辑一致。
func (s *targetStatsSampler) sampleOnce(ctx context.Context) error {
	base, err := url.Parse(s.opts.ClashAPI)
	if err != nil {
		return fmt.Errorf("invalid clash api url: %w", err)
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/connections"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("clash api status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var snap clashConnections
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&snap); err != nil {
		return err
	}

	seen := map[string]bool{}
	type done struct {
		key   targetSampleKey
		delta connBaseline
	}
	deltas := make([]done, 0, len(snap.Connections))
	for i := range snap.Connections {
		c := &snap.Connections[i]
		id := strings.TrimSpace(c.ID)
		if id == "" {
			continue
		}
		seen[id] = true
		base := s.baselines[id]
		cur := connBaseline{Up: c.Upload, Down: c.Download}
		s.baselines[id] = cur
		du, dd := cur.Up-base.Up, cur.Down-base.Down
		if du < 0 {
			du = cur.Up
		}
		if dd < 0 {
			dd = cur.Down
		}
		if du <= 0 && dd <= 0 {
			continue
		}
		// inbound 形如 "hysteria2/hysteria2-in"，取 "/" 后的 tag
		inbound := c.Metadata.Inbound
		if idx := strings.LastIndex(inbound, "/"); idx >= 0 {
			inbound = inbound[idx+1:]
		}
		target := targetKeyLabel(c.Metadata.Host, splitHostPortIP(c.Metadata.DestinationIP), "")
		if target == "" {
			continue
		}
		deltas = append(deltas, done{key: targetSampleKey{Inbound: inbound, Target: target}, delta: connBaseline{Up: du, Down: dd}})
	}
	// 结清已关闭连接的基线
	for id := range s.baselines {
		if !seen[id] {
			delete(s.baselines, id)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range deltas {
		v, ok := s.acc[d.key]
		if !ok {
			v = &targetSampleValue{}
			s.acc[d.key] = v
		}
		v.Up += d.delta.Up
		v.Down += d.delta.Down
	}
	s.lastAt = time.Now()
	s.lastError = nil
	return nil
}

func (s *targetStatsSampler) run() {
	if strings.TrimSpace(s.opts.ClashAPI) == "" {
		return
	}
	interval := 15 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := s.sampleOnce(ctx)
		cancel()
		s.mu.Lock()
		s.lastError = err
		s.mu.Unlock()
		<-ticker.C
	}
}

// drain 返回自上次 drain 以来累计的增量（分钟级采集对齐）。
func (s *targetStatsSampler) drain() (map[targetSampleKey]targetSampleValue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.lastError
	s.lastError = nil
	if len(s.acc) == 0 {
		return map[targetSampleKey]targetSampleValue{}, err
	}
	out := s.acc
	s.acc = map[targetSampleKey]*targetSampleValue{}
	result := map[targetSampleKey]targetSampleValue{}
	for k, v := range out {
		result[k] = *v
	}
	return result, err
}

func sortedTargetKeys(m map[targetSampleKey]targetSampleValue) []targetSampleKey {
	keys := make([]targetSampleKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Inbound != keys[j].Inbound {
			return keys[i].Inbound < keys[j].Inbound
		}
		return keys[i].Target < keys[j].Target
	})
	return keys
}
