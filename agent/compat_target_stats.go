package main

import (
	"net/http"
	"strings"
)

// compatTargetStats 返回自上次调用以来的 (入站, 目标) 流量增量，供中心面板
// 每分钟采集并写入 target_stats。响应与 2S-UI apiv2 信封一致。
func (a *Agent) compatTargetStats(w http.ResponseWriter, _ *http.Request) {
	if a.targets == nil || strings.TrimSpace(a.opts.ClashAPI) == "" {
		writeCompat(w, http.StatusOK, map[string]any{
			"enabled": false,
			"items":   []map[string]any{},
		})
		return
	}
	acc, err := a.targets.drain()
	items := make([]map[string]any, 0, len(acc))
	for _, k := range sortedTargetKeys(acc) {
		v := acc[k]
		if v.Up <= 0 && v.Down <= 0 {
			continue
		}
		items = append(items, map[string]any{
			"inbound": k.Inbound,
			"target":  k.Target,
			"up":      v.Up,
			"down":    v.Down,
		})
	}
	payload := map[string]any{
		"enabled": true,
		"items":   items,
	}
	if err != nil {
		payload["sampleError"] = err.Error()
	}
	writeCompat(w, http.StatusOK, payload)
}
