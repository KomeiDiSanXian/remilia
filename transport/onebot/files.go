package onebot

// files.go 实现群文件管理与图片 OCR。
//
// OneBot v11 标准/常见扩展 action：
//   - get_group_root_files / get_group_files_by_folder
//   - upload_group_file / get_group_file_url / delete_group_file
//   - ocr_image
//
// 实现方不支持某 action 时，callAPI 会把错误包装成 transport.ErrNotSupported。

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const base64FilePrefix = "base64://"

type groupFileItem struct {
	FileID       string `json:"file_id"`
	FileName     string `json:"file_name"`
	FileSize     int64  `json:"file_size"`
	UploadTime   int64  `json:"upload_time"`
	Uploader     int64  `json:"uploader"`
	UploaderName string `json:"uploader_name"`
	BusID        int64  `json:"busid"`
}

type groupFileList struct {
	Files []groupFileItem `json:"files"`
}

func (f groupFileItem) file() transport.GroupFile {
	uploader := strconv.FormatInt(f.Uploader, 10)
	if f.Uploader == 0 {
		uploader = f.UploaderName
	}
	out := transport.GroupFile{
		ID:       f.FileID,
		Name:     f.FileName,
		Size:     f.FileSize,
		Uploader: uploader,
		BusID:    f.BusID,
	}
	if f.UploadTime != 0 {
		out.UploadTime = time.Unix(f.UploadTime, 0)
	}
	return out
}

// ListGroupFiles 实现 transport.GroupFileManager。
//
// folderID 为空时读取根目录，否则按 folder_id 读取子目录；只返回文件，
// 文件夹条目被忽略（GroupFile 没有文件夹语义）。
func (a *Adapter) ListGroupFiles(ctx context.Context, groupID, folderID string) ([]transport.GroupFile, error) {
	action := "get_group_root_files"
	params := map[string]any{"group_id": groupID}
	if folderID != "" {
		action = "get_group_files_by_folder"
		params["folder_id"] = folderID
	}
	var out groupFileList
	if err := a.callAPI(ctx, action, params, &out); err != nil {
		return nil, err
	}
	files := make([]transport.GroupFile, 0, len(out.Files))
	for _, f := range out.Files {
		files = append(files, f.file())
	}
	return files, nil
}

// UploadGroupFile 实现 transport.GroupFileManager。
func (a *Adapter) UploadGroupFile(ctx context.Context, groupID string, file transport.GroupFileUpload) error {
	source, name, err := groupFileSource(file)
	if err != nil {
		return err
	}
	params := map[string]any{
		"group_id": groupID,
		"file":     source,
		"name":     name,
	}
	// OneBot v11 的 folder 参数是可选的文件夹 ID；空表示根目录。
	if file.FolderID != "" {
		params["folder"] = file.FolderID
	}
	return a.callAPI(ctx, "upload_group_file", params, nil)
}

// groupFileSource 把平台无关的上传源转换成 OneBot 的 file/name 参数。
//
// 优先级 Data > URL > Path：Data 走 base64://，URL 原样传递，Path 原样传递。
func groupFileSource(file transport.GroupFileUpload) (source, name string, err error) {
	name = strings.TrimSpace(file.Name)
	switch {
	case len(file.Data) > 0:
		if name == "" {
			return "", "", errors.New("onebot: upload group file requires name for data")
		}
		return base64FilePrefix + base64.StdEncoding.EncodeToString(file.Data), name, nil
	case file.URL != "":
		if name == "" {
			return "", "", errors.New("onebot: upload group file requires name for url")
		}
		return file.URL, name, nil
	case file.Path != "":
		if name == "" {
			name = filepath.Base(file.Path)
		}
		return file.Path, name, nil
	default:
		return "", "", errors.New("onebot: upload group file requires path, url or data")
	}
}

// GetGroupFileURL 实现 transport.GroupFileManager。
func (a *Adapter) GetGroupFileURL(ctx context.Context, groupID, fileID string) (string, error) {
	if fileID == "" {
		return "", errors.New("onebot: group file id is required")
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := a.callAPI(ctx, "get_group_file_url", map[string]any{
		"group_id": groupID,
		"file_id":  fileID,
	}, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", errors.New("onebot: get_group_file_url returned empty url")
	}
	return out.URL, nil
}

// DeleteGroupFile 实现 transport.GroupFileManager。
func (a *Adapter) DeleteGroupFile(ctx context.Context, groupID, fileID string) error {
	if fileID == "" {
		return errors.New("onebot: group file id is required")
	}
	return a.callAPI(ctx, "delete_group_file", map[string]any{
		"group_id": groupID,
		"file_id":  fileID,
	}, nil)
}

type ocrText struct {
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"`
}

// OCRImage 实现 transport.OCRService。
//
// OneBot 的 ocr_image 返回 texts 数组；这里按实现方给出的顺序逐行拼接，
// 忽略置信度（调用方只需要文本）。
func (a *Adapter) OCRImage(ctx context.Context, image string) (string, error) {
	if strings.TrimSpace(image) == "" {
		return "", errors.New("onebot: ocr image is required")
	}
	var out struct {
		Texts []ocrText `json:"texts"`
	}
	if err := a.callAPI(ctx, "ocr_image", map[string]any{"image": image}, &out); err != nil {
		return "", err
	}
	if len(out.Texts) == 0 {
		return "", nil
	}
	// 有些实现返回的 texts 是并行识别结果而不是阅读顺序；稳定排序会破坏
	// 语义，因此只在保留原顺序的前提下去掉空行。
	lines := make([]string, 0, len(out.Texts))
	for _, t := range out.Texts {
		if strings.TrimSpace(t.Text) == "" {
			continue
		}
		lines = append(lines, t.Text)
	}
	return strings.Join(lines, "\n"), nil
}

var (
	_ transport.GroupFileManager = (*Adapter)(nil)
	_ transport.OCRService       = (*Adapter)(nil)
)
