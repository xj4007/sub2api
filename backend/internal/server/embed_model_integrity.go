package server

import (
	_ "embed"
)

// modelIntegrityPageHTML 是模型指纹智商检测公开页面的 HTML 内容（编译期嵌入）。
//
//go:embed static/model-integrity.html
var modelIntegrityPageHTML []byte
