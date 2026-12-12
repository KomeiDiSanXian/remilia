package qq

// material.go 实现 QQ 官方素材库（Markdown 图片）能力。
//
// 平台流程是三步：POST /v2/media-images/prepare 申请上传，PUT 预签名 URL
// 直传二进制，再 POST /v2/media-images/complete 换取 qqbot-media:// 引用。
// 素材与机器人绑定，单机器人默认 100 张、单图 10MB。
//
// https://bot.q.qq.com/wiki/develop/api-v2/server-inter/message/material-management.html

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// materialMaxImageBytes 是单张素材图片的平台硬限制。
	materialMaxImageBytes = 10 << 20
	// materialPageLimit 是素材列表的单页条数（平台默认上限 100）。
	materialPageLimit = 100
	// maxMaterialPages 防止游标异常时无限翻页。
	maxMaterialPages = 20
)

type qqMaterial struct {
	ImageID    string `json:"image_id"`
	URL        string `json:"url"`
	FileName   string `json:"file_name"`
	PreviewURL string `json:"preview_url"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  int64  `json:"expires_at"`
}

func (m qqMaterial) material() transport.Material {
	out := transport.Material{
		ID:   m.ImageID,
		URL:  m.URL,
		Name: m.FileName,
	}
	if m.CreatedAt > 0 {
		out.CreatedAt = time.Unix(m.CreatedAt, 0)
	}
	if m.ExpiresAt > 0 {
		out.ExpiresAt = time.Unix(m.ExpiresAt, 0)
	}
	if ext := strings.ToLower(filepath.Ext(m.FileName)); ext != "" {
		out.MIME = mimeForExt(ext)
	}
	return out
}

// UploadMaterial 实现 transport.MaterialManager。
func (a *Adapter) UploadMaterial(ctx context.Context, upload transport.MaterialUpload) (transport.Material, error) {
	if err := a.requireMaterialAPI(); err != nil {
		return transport.Material{}, err
	}
	if len(upload.Data) == 0 {
		return transport.Material{}, fmt.Errorf("qq: material data is empty")
	}
	if len(upload.Data) > materialMaxImageBytes {
		return transport.Material{}, fmt.Errorf("qq: material image exceeds 10MB limit")
	}
	contentType, ext, err := materialImageType(upload.Name, upload.MIME, upload.Data)
	if err != nil {
		return transport.Material{}, err
	}
	fileName := materialFileName(upload.Name, ext)
	token, err := a.accessToken(ctx)
	if err != nil {
		return transport.Material{}, err
	}
	raw, err := a.doJSON(ctx, token, http.MethodPost, "/v2/media-images/prepare", map[string]any{
		"file_name":    fileName,
		"file_size":    len(upload.Data),
		"content_type": contentType,
		"md5":          md5Hex(upload.Data),
		"sha1":         sha1Hex(upload.Data),
	})
	if err != nil {
		return transport.Material{}, qqOptionalError(err)
	}
	var prepared struct {
		UploadID     string `json:"upload_id"`
		PresignedURL string `json:"presigned_url"`
	}
	if err := jsonx.Unmarshal(raw, &prepared); err != nil {
		return transport.Material{}, fmt.Errorf("qq: decode material prepare: %w", err)
	}
	if prepared.UploadID == "" || prepared.PresignedURL == "" {
		return transport.Material{}, fmt.Errorf("qq: material prepare returned no upload_id/presigned_url")
	}
	etag, err := a.putPresigned(ctx, prepared.PresignedURL, contentType, upload.Data)
	if err != nil {
		return transport.Material{}, err
	}
	if etag == "" {
		// COS 未返回 ETag 时平台仍接受本地计算的 MD5。
		etag = md5Hex(upload.Data)
	}
	raw, err = a.doJSON(ctx, token, http.MethodPost, "/v2/media-images/complete", map[string]any{
		"upload_id": prepared.UploadID,
		"md5":       etag,
	})
	if err != nil {
		return transport.Material{}, qqOptionalError(err)
	}
	var completed struct {
		ImageID    string `json:"image_id"`
		URL        string `json:"url"`
		TTL        int64  `json:"ttl"`
		PreviewURL string `json:"preview_url"`
	}
	if err := jsonx.Unmarshal(raw, &completed); err != nil {
		return transport.Material{}, fmt.Errorf("qq: decode material complete: %w", err)
	}
	if completed.ImageID == "" || completed.URL == "" {
		return transport.Material{}, fmt.Errorf("qq: material complete returned no image_id/url")
	}
	now := time.Now()
	material := transport.Material{
		ID:        completed.ImageID,
		URL:       completed.URL,
		Name:      fileName,
		MIME:      contentType,
		Size:      int64(len(upload.Data)),
		CreatedAt: now,
	}
	if completed.TTL > 0 {
		material.ExpiresAt = now.Add(time.Duration(completed.TTL) * time.Second)
	}
	return material, nil
}

// ListMaterials 实现 transport.MaterialManager（自动跟随 next_cursor）。
func (a *Adapter) ListMaterials(ctx context.Context) ([]transport.Material, error) {
	if err := a.requireMaterialAPI(); err != nil {
		return nil, err
	}
	token, err := a.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	var out []transport.Material
	cursor := ""
	for page := 0; page < maxMaterialPages; page++ {
		path := "/v2/media-images?limit=" + fmt.Sprint(materialPageLimit)
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, token, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, qqOptionalError(err)
		}
		var result struct {
			Images     []qqMaterial `json:"images"`
			NextCursor string       `json:"next_cursor"`
			Total      int          `json:"total"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("qq: decode material list: %w", err)
		}
		for _, item := range result.Images {
			out = append(out, item.material())
		}
		// 游标不前进时终止，避免服务端回环把调用方卡死。
		if result.NextCursor == "" || result.NextCursor == cursor {
			return out, nil
		}
		cursor = result.NextCursor
	}
	return out, nil
}

// GetMaterial 实现 transport.MaterialManager。
//
// QQ 没有单素材查询接口，这里在列表结果中按 image_id 查找。
func (a *Adapter) GetMaterial(ctx context.Context, materialID string) (transport.Material, error) {
	if err := a.requireMaterialAPI(); err != nil {
		return transport.Material{}, err
	}
	if strings.TrimSpace(materialID) == "" {
		return transport.Material{}, fmt.Errorf("qq: material id is empty")
	}
	materials, err := a.ListMaterials(ctx)
	if err != nil {
		return transport.Material{}, err
	}
	for _, material := range materials {
		if material.ID == materialID {
			return material, nil
		}
	}
	return transport.Material{}, fmt.Errorf("qq: material %q not found", materialID)
}

// DeleteMaterial 实现 transport.MaterialManager。
func (a *Adapter) DeleteMaterial(ctx context.Context, materialID string) error {
	if err := a.requireMaterialAPI(); err != nil {
		return err
	}
	if strings.TrimSpace(materialID) == "" {
		return fmt.Errorf("qq: material id is empty")
	}
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	_, err = a.doJSON(ctx, token, http.MethodDelete, "/v2/media-images/"+url.PathEscape(materialID)+"/delete", map[string]any{})
	return qqOptionalError(err)
}

// requireMaterialAPI 检查素材库所需的机器人凭据。
func (a *Adapter) requireMaterialAPI() error {
	if a == nil || a.client == nil || a.cfg.AppID == "" || a.cfg.AppSecret == "" {
		return fmt.Errorf("%w: qq material library requires app_id/app_secret", transport.ErrNotSupported)
	}
	return nil
}

// putPresigned 把素材二进制 PUT 到预签名 URL，并返回响应 ETag。
func (a *Adapter) putPresigned(ctx context.Context, presignedURL, contentType string, data []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, presignedURL, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("qq: material upload: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("qq: material upload status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return strings.Trim(resp.Header.Get("ETag"), `"`), nil
}

// materialImageType 决定素材图片的 MIME 与推荐扩展名。
//
// 优先用二进制魔数（声明不可靠），其次声明 MIME，最后看文件名扩展名。
func materialImageType(name, declared string, data []byte) (contentType, ext string, err error) {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G'}):
		return "image/png", ".png", nil
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg", ".jpg", nil
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif", ".gif", nil
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp", ".webp", nil
	}
	switch strings.ToLower(strings.TrimSpace(declared)) {
	case "image/png":
		return "image/png", ".png", nil
	case "image/jpeg", "image/jpg":
		return "image/jpeg", ".jpg", nil
	case "image/gif":
		return "image/gif", ".gif", nil
	case "image/webp":
		return "image/webp", ".webp", nil
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png", ".png", nil
	case ".jpg", ".jpeg":
		return "image/jpeg", ".jpg", nil
	case ".gif":
		return "image/gif", ".gif", nil
	case ".webp":
		return "image/webp", ".webp", nil
	}
	return "", "", fmt.Errorf("qq: unsupported material image type (platform accepts png/jpeg/gif/webp only)")
}

// materialFileName 保证文件名扩展名与嗅探到的 MIME 一致。
func materialFileName(name, ext string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "image" + ext
	}
	current := filepath.Ext(name)
	if strings.EqualFold(current, ext) {
		return name
	}
	if current == "" {
		return name + ext
	}
	// 扩展名与内容不一致时以内容为准，避免平台 40035001（扩展名/MIME 不匹配）。
	return strings.TrimSuffix(name, current) + ext
}

// qqOptionalError 把 QQ 的“接口不存在/不支持”错误包装为 ErrNotSupported。
func qqOptionalError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "status 404") || strings.Contains(msg, "status 501") ||
		strings.Contains(msg, "unsupported") || strings.Contains(msg, "not support") ||
		strings.Contains(msg, "not implemented") || strings.Contains(msg, "不支持") {
		return fmt.Errorf("%w: %v", transport.ErrNotSupported, err)
	}
	return err
}

var _ transport.MaterialManager = (*Adapter)(nil)
