package service

import (
	"encoding/xml"
	"io"
	"regexp"
	"strings"
)

// 鹈鹕图来自不可信的上游模型输出。脚本端先清洗，服务端再用 XML token
// 白名单验证一次；不通过时静默丢弃 SVG。页面最终以 <img> 渲染，不注入 HTML。
const modelIntegrityMaxSVGBytes = 512 * 1024

var (
	svgURLPattern      = regexp.MustCompile(`(?i)url\((.*?)\)`)
	svgAllowedElements = map[string]struct{}{
		"svg": {}, "g": {}, "defs": {}, "path": {}, "rect": {}, "circle": {}, "ellipse": {},
		"line": {}, "polyline": {}, "polygon": {}, "text": {}, "tspan": {}, "textPath": {},
		"linearGradient": {}, "radialGradient": {}, "stop": {}, "animate": {}, "animateTransform": {},
		"animateMotion": {}, "mpath": {}, "set": {}, "title": {}, "desc": {}, "style": {},
		"clipPath": {}, "mask": {}, "pattern": {}, "marker": {}, "use": {}, "symbol": {},
	}
	svgAllowedAttributes = map[string]struct{}{
		"id": {}, "class": {}, "style": {}, "transform": {}, "opacity": {}, "fill": {}, "stroke": {},
		"stroke-width": {}, "stroke-linecap": {}, "stroke-linejoin": {}, "stroke-dasharray": {},
		"stroke-dashoffset": {}, "fill-rule": {}, "clip-rule": {}, "clip-path": {}, "d": {},
		"cx": {}, "cy": {}, "r": {}, "rx": {}, "ry": {}, "x": {}, "y": {}, "x1": {}, "y1": {},
		"x2": {}, "y2": {}, "width": {}, "height": {}, "points": {}, "viewBox": {},
		"preserveAspectRatio": {}, "xmlns": {}, "xlink": {}, "font-size": {}, "font-family": {},
		"font-weight": {}, "text-anchor": {}, "dominant-baseline": {}, "offset": {}, "stop-color": {},
		"stop-opacity": {}, "gradientUnits": {}, "gradientTransform": {}, "attributeName": {},
		"attributeType": {}, "type": {}, "from": {}, "to": {}, "by": {}, "values": {}, "dur": {},
		"begin": {}, "end": {}, "repeatCount": {}, "repeatDur": {}, "keyTimes": {}, "keySplines": {},
		"calcMode": {}, "additive": {}, "accumulate": {}, "restart": {}, "path": {}, "rotate": {},
		"href": {}, "filter": {}, "mask": {}, "marker-start": {}, "marker-mid": {}, "marker-end": {},
	}
)

func safeModelIntegritySVGValue(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	for _, bad := range []string{"javascript:", "data:", "file:", "expression(", "@import"} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	// 命名空间是唯一允许的 http(s) 值。
	if strings.Contains(lower, "http:") || strings.Contains(lower, "https:") {
		return lower == "http://www.w3.org/2000/svg" || lower == "http://www.w3.org/1999/xlink"
	}
	for _, match := range svgURLPattern.FindAllStringSubmatch(lower, -1) {
		if len(match) < 2 || !strings.HasPrefix(strings.Trim(strings.TrimSpace(match[1]), `'"`), "#") {
			return false
		}
	}
	return true
}

// validatePublicSVG validates one XML/SVG document and returns it unchanged.
// Invalid or unsafe content returns an empty string.
func validatePublicSVG(input string) string {
	input = strings.TrimSpace(input)
	if input == "" || len(input) > modelIntegrityMaxSVGBytes || !strings.HasPrefix(strings.ToLower(input), "<svg") {
		return ""
	}
	decoder := xml.NewDecoder(strings.NewReader(input))
	depth := 0
	rootSeen := false
	rootClosed := false
	styleDepth := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ""
		}
		switch value := token.(type) {
		case xml.StartElement:
			name := value.Name.Local
			if _, ok := svgAllowedElements[name]; !ok || rootClosed {
				return ""
			}
			if depth == 0 {
				if rootSeen || name != "svg" {
					return ""
				}
				rootSeen = true
			}
			for _, attr := range value.Attr {
				attrName := attr.Name.Local
				if _, ok := svgAllowedAttributes[attrName]; !ok || strings.HasPrefix(strings.ToLower(attrName), "on") {
					return ""
				}
				if !safeModelIntegritySVGValue(attr.Value) {
					return ""
				}
			}
			depth++
			if name == "style" {
				styleDepth = depth
			}
		case xml.EndElement:
			if depth == 0 {
				return ""
			}
			if value.Name.Local == "style" && styleDepth == depth {
				styleDepth = 0
			}
			depth--
			if depth == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(value)) != "" {
				return ""
			}
			if styleDepth > 0 && !safeModelIntegritySVGValue(string(value)) {
				return ""
			}
		case xml.Directive, xml.ProcInst:
			return ""
		}
	}
	if !rootSeen || depth != 0 {
		return ""
	}
	return input
}
