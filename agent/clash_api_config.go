package main

import (
	"encoding/json"
	"net/url"
	"strings"
)

// syncClashAPI 在 Agent 显式配置了 clash_api 地址时，把
// experimental.clash_api 写进即将下发的配置。
//
// 为什么必须由 Agent 注入：节点的配置整体由中心面板推送覆盖，
// 手工在 /etc/sing-box/config.json 里加的 clash_api 会在下一次同步时被抹掉，
// 目标网站统计随之静默失效。只有 Agent 显式带 -clash-api 时才会注入，
// 不配置就完全不碰配置。
func (a *Agent) syncClashAPI(raw []byte) []byte {
	listen := clashListenAddr(a.opts.ClashAPI)
	if listen == "" {
		return raw
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return raw
	}
	experimental, ok := root["experimental"].(map[string]any)
	if !ok {
		if root["experimental"] != nil {
			// 存在但不是对象，配置本身有问题，交给 validate 报错
			return raw
		}
		experimental = map[string]any{}
		root["experimental"] = experimental
	}
	clash, ok := experimental["clash_api"].(map[string]any)
	if !ok {
		if experimental["clash_api"] != nil {
			return raw
		}
		clash = map[string]any{}
		experimental["clash_api"] = clash
	}
	// 已有控制器但指向别处时不覆盖：那是运维自己配的，覆盖会让他的
	// 客户端连不上。
	if current, _ := clash["external_controller"].(string); strings.TrimSpace(current) != "" && current != listen {
		return raw
	}
	clash["external_controller"] = listen
	encoded, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return encoded
}

// clashListenAddr 把 Agent 的 clash_api URL 归一成 sing-box 需要的
// host:port 形式；无法解析时返回空串，表示不注入。
func clashListenAddr(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return ""
		}
		return u.Host
	}
	return raw
}
