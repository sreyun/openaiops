package main

import (
	"encoding/base64"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Attachment 工单 / 事件评论 / 工单创建时的证据附件（图片 base64 或解析后的文本）。
// 与 AI 聊天的 images/files 载荷对齐，便于 Web / App 复用同一套客户端准备逻辑。
type Attachment struct {
	Name string `json:"name"`
	Mime string `json:"mime,omitempty"`
	Kind string `json:"kind"`           // image | file
	Data string `json:"data,omitempty"` // 图片：无 data: 前缀的 base64
	Text string `json:"text,omitempty"` // 文件：解析/原文文本
}

const (
	maxAttachmentsPerComment = 6
	maxAttachImageBytes      = 2 * 1024 * 1024 // base64 字符串长度上限约 2MB
	maxAttachTextRunes       = 100_000
)

// oversizedAttachment returns the name of the first image attachment whose base64
// payload exceeds maxAttachImageBytes (sanitizeAttachments drops such images), so
// a handler can answer 400 instead of silently losing the image.
func oversizedAttachment(in []Attachment) (string, bool) {
	for _, a := range in {
		// Same classification as sanitizeAttachments.
		data := strings.TrimSpace(a.Data)
		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		if kind != "image" && kind != "file" {
			if data != "" {
				kind = "image"
			} else {
				kind = "file"
			}
		}
		if kind == "image" && len(data) > maxAttachImageBytes {
			name := strings.TrimSpace(a.Name)
			if name == "" {
				name = "image"
			}
			return name, true
		}
	}
	return "", false
}

// rejectOversizedAttachments answers 400 for an oversized image attachment.
func rejectOversizedAttachments(w http.ResponseWriter, in []Attachment) bool {
	if name, bad := oversizedAttachment(in); bad {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "图片附件过大（" + name + "）：单张图片 base64 不能超过 2MB，请压缩后重试",
		})
		return true
	}
	return false
}

// sanitizeAttachments 裁剪数量与体积，丢弃空条目。
func sanitizeAttachments(in []Attachment) []Attachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]Attachment, 0, len(in))
	for _, a := range in {
		if len(out) >= maxAttachmentsPerComment {
			break
		}
		a.Name = strings.TrimSpace(a.Name)
		a.Mime = strings.TrimSpace(a.Mime)
		a.Kind = strings.ToLower(strings.TrimSpace(a.Kind))
		a.Data = strings.TrimSpace(a.Data)
		a.Text = strings.TrimSpace(a.Text)
		if a.Kind != "image" && a.Kind != "file" {
			if a.Data != "" {
				a.Kind = "image"
			} else {
				a.Kind = "file"
			}
		}
		if a.Kind == "image" {
			if a.Data == "" {
				continue
			}
			// Never store a cut-off image: truncating base64 mid-stream yields an
			// undecodable / broken image that was then persisted on the timeline.
			// HTTP handlers reject oversized images up front (oversizedAttachment).
			if len(a.Data) > maxAttachImageBytes {
				continue
			}
			// The data is rendered as a data: URL: accept only real base64 of a raster
			// image type (no markup, no javascript:, no SVG with scripts).
			if !attachmentImageMimeOK(a.Mime) || !attachmentBase64OK(a.Data) {
				continue
			}
			if a.Name == "" {
				a.Name = "image"
			}
			a.Text = "" // 图片不存文本
		} else {
			if a.Text == "" && a.Data == "" {
				continue
			}
			// 文件优先存 Text；若只有 Data（未解析）则丢弃过大的二进制以免撑爆快照
			if a.Text == "" {
				continue
			}
			if utf8.RuneCountInString(a.Text) > maxAttachTextRunes {
				r := []rune(a.Text)
				a.Text = string(r[:maxAttachTextRunes]) + "…"
			}
			a.Data = ""
			if a.Name == "" {
				a.Name = "file.txt"
			}
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// attachmentImageMimeOK reports whether mime is an allowed raster image type
// (empty means the default image/png).
func attachmentImageMimeOK(mime string) bool {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "", "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp", "image/bmp", "image/avif":
		return true
	}
	return false
}

// attachmentBase64OK reports whether data is valid standard base64.
func attachmentBase64OK(data string) bool {
	_, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(data), ""))
	return err == nil
}
