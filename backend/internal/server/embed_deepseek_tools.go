package server

import (
	_ "embed"
)

// deepseekToolsPageHTML 是 DeepSeek 工具接口使用说明公开页面的 HTML 内容（编译期嵌入）。
// 页面由通知链接直接打开，不经过前端 SPA 路由。
//
//go:embed static/deepseek-tools.html
var deepseekToolsPageHTML []byte
