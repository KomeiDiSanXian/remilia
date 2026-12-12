package milky

// files.go 实现 Milky 群文件目录管理与文件移动/重命名。
//
// Milky action（与 v1 同名）：
//   - get_group_files / upload_group_file / get_group_file_download_url / delete_group_file
//   - move_group_file / rename_group_file
//   - create_group_folder / rename_group_folder / delete_group_folder
//
// 服务端不认识某个 action 时，call 会把错误包装成 transport.ErrNotSupported。

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const milkyBase64Prefix = "base64://"

// milkyGroupFile 是 get_group_files 返回的单个文件条目。
type milkyGroupFile struct {
	GroupID         int64  `json:"group_id"`
	FileID          string `json:"file_id"`
	FileName        string `json:"file_name"`
	ParentFolderID  string `json:"parent_folder_id"`
	FileSize        int64  `json:"file_size"`
	UploadedTime    int64  `json:"uploaded_time"`
	UploaderID      int64  `json:"uploader_id"`
	DownloadedTimes int    `json:"downloaded_times"`
}

func (f milkyGroupFile) file() transport.GroupFile {
	out := transport.GroupFile{ID: f.FileID, Name: f.FileName, Size: f.FileSize}
	if f.UploaderID != 0 {
		out.Uploader = strconv.FormatInt(f.UploaderID, 10)
	}
	if f.UploadedTime != 0 {
		out.UploadTime = time.Unix(f.UploadedTime, 0)
	}
	return out
}

// milkyGroupFolder 是 get_group_files 返回的文件夹条目。
type milkyGroupFolder struct {
	GroupID          int64  `json:"group_id"`
	FolderID         string `json:"folder_id"`
	ParentFolderID   string `json:"parent_folder_id"`
	FolderName       string `json:"folder_name"`
	CreatedTime      int64  `json:"created_time"`
	LastModifiedTime int64  `json:"last_modified_time"`
	CreatorID        int64  `json:"creator_id"`
	FileCount        int    `json:"file_count"`
}

func (f milkyGroupFolder) folder() transport.GroupFolder {
	out := transport.GroupFolder{
		ID:        f.FolderID,
		Name:      f.FolderName,
		ParentID:  f.ParentFolderID,
		FileCount: f.FileCount,
	}
	if f.CreatorID != 0 {
		out.Creator = strconv.FormatInt(f.CreatorID, 10)
	}
	if f.CreatedTime != 0 {
		out.CreatedAt = time.Unix(f.CreatedTime, 0)
	}
	return out
}

// milkyGroupDir 是 get_group_files 的 data：文件与子文件夹一起返回。
type milkyGroupDir struct {
	Files   []milkyGroupFile   `json:"files"`
	Folders []milkyGroupFolder `json:"folders"`
}

// groupDir 读取 groupID 下 folderID 目录的内容；folderID 为空时是根目录。
func (a *Adapter) groupDir(ctx context.Context, groupID, folderID string) (milkyGroupDir, error) {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return milkyGroupDir{}, err
	}
	var out milkyGroupDir
	params := map[string]any{"group_id": gid, "parent_folder_id": folderID}
	if err := a.call(ctx, "get_group_files", params, &out); err != nil {
		return milkyGroupDir{}, err
	}
	return out, nil
}

// ListGroupFiles 实现 transport.GroupFileManager（只返回文件）。
func (a *Adapter) ListGroupFiles(ctx context.Context, groupID, folderID string) ([]transport.GroupFile, error) {
	dir, err := a.groupDir(ctx, groupID, folderID)
	if err != nil {
		return nil, err
	}
	files := make([]transport.GroupFile, 0, len(dir.Files))
	for _, f := range dir.Files {
		files = append(files, f.file())
	}
	return files, nil
}

// ListGroupFolders 实现 transport.GroupFolderManager。
func (a *Adapter) ListGroupFolders(ctx context.Context, groupID, folderID string) ([]transport.GroupFolder, error) {
	dir, err := a.groupDir(ctx, groupID, folderID)
	if err != nil {
		return nil, err
	}
	folders := make([]transport.GroupFolder, 0, len(dir.Folders))
	for _, f := range dir.Folders {
		folders = append(folders, f.folder())
	}
	return folders, nil
}

// UploadGroupFile 实现 transport.GroupFileManager。
//
// GroupFileUpload 的三个来源按 Data > URL > Path 取值：Data 和本地 Path 都以
// base64:// 发送（服务端不必能读到本机路径），URL 原样透传。
func (a *Adapter) UploadGroupFile(ctx context.Context, groupID string, file transport.GroupFileUpload) error {
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	uri, name, err := groupFileURI(file)
	if err != nil {
		return err
	}
	return a.call(ctx, "upload_group_file", map[string]any{
		"group_id":         gid,
		"parent_folder_id": file.FolderID,
		"file_uri":         uri,
		"file_name":        name,
	}, nil)
}

// groupFileURI 把平台无关的上传源转换成 Milky 的 file_uri/file_name。
func groupFileURI(file transport.GroupFileUpload) (uri, name string, err error) {
	name = strings.TrimSpace(file.Name)
	switch {
	case len(file.Data) > 0:
		if name == "" {
			return "", "", errors.New("milky: upload group file requires name for data")
		}
		return milkyBase64Prefix + base64.StdEncoding.EncodeToString(file.Data), name, nil
	case file.URL != "":
		if name == "" {
			return "", "", errors.New("milky: upload group file requires name for url")
		}
		return file.URL, name, nil
	case file.Path != "":
		raw, readErr := os.ReadFile(file.Path)
		if readErr != nil {
			return "", "", fmt.Errorf("milky: read group file: %w", readErr)
		}
		if name == "" {
			name = filepath.Base(file.Path)
		}
		return milkyBase64Prefix + base64.StdEncoding.EncodeToString(raw), name, nil
	default:
		return "", "", errors.New("milky: upload group file requires path, url or data")
	}
}

// GetGroupFileURL 实现 transport.GroupFileManager。
func (a *Adapter) GetGroupFileURL(ctx context.Context, groupID, fileID string) (string, error) {
	if strings.TrimSpace(fileID) == "" {
		return "", errors.New("milky: group file id is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return "", err
	}
	var out struct {
		DownloadURL string `json:"download_url"`
	}
	if err := a.call(ctx, "get_group_file_download_url", map[string]any{"group_id": gid, "file_id": fileID}, &out); err != nil {
		return "", err
	}
	if out.DownloadURL == "" {
		return "", errors.New("milky: get_group_file_download_url returned empty url")
	}
	return out.DownloadURL, nil
}

// DeleteGroupFile 实现 transport.GroupFileManager。
func (a *Adapter) DeleteGroupFile(ctx context.Context, groupID, fileID string) error {
	if strings.TrimSpace(fileID) == "" {
		return errors.New("milky: group file id is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	return a.call(ctx, "delete_group_file", map[string]any{"group_id": gid, "file_id": fileID}, nil)
}

// MoveGroupFile 实现 transport.GroupFileMover。
func (a *Adapter) MoveGroupFile(ctx context.Context, groupID, fileID, parentFolderID, targetFolderID string) error {
	if strings.TrimSpace(fileID) == "" {
		return errors.New("milky: group file id is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	return a.call(ctx, "move_group_file", map[string]any{
		"group_id":         gid,
		"file_id":          fileID,
		"parent_folder_id": parentFolderID,
		"target_folder_id": targetFolderID,
	}, nil)
}

// RenameGroupFile 实现 transport.GroupFileMover。
func (a *Adapter) RenameGroupFile(ctx context.Context, groupID, fileID, parentFolderID, name string) error {
	if strings.TrimSpace(fileID) == "" {
		return errors.New("milky: group file id is required")
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("milky: group file name is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	return a.call(ctx, "rename_group_file", map[string]any{
		"group_id":         gid,
		"file_id":          fileID,
		"parent_folder_id": parentFolderID,
		"new_file_name":    name,
	}, nil)
}

// CreateGroupFolder 实现 transport.GroupFolderManager。
func (a *Adapter) CreateGroupFolder(ctx context.Context, groupID, name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("milky: group folder name is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return "", err
	}
	var out struct {
		FolderID string `json:"folder_id"`
	}
	if err := a.call(ctx, "create_group_folder", map[string]any{"group_id": gid, "folder_name": name}, &out); err != nil {
		return "", err
	}
	if out.FolderID == "" {
		return "", errors.New("milky: create_group_folder returned empty id")
	}
	return out.FolderID, nil
}

// RenameGroupFolder 实现 transport.GroupFolderManager。
func (a *Adapter) RenameGroupFolder(ctx context.Context, groupID, folderID, name string) error {
	if strings.TrimSpace(folderID) == "" {
		return errors.New("milky: group folder id is required")
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("milky: group folder name is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	return a.call(ctx, "rename_group_folder", map[string]any{
		"group_id":        gid,
		"folder_id":       folderID,
		"new_folder_name": name,
	}, nil)
}

// DeleteGroupFolder 实现 transport.GroupFolderManager。
func (a *Adapter) DeleteGroupFolder(ctx context.Context, groupID, folderID string) error {
	if strings.TrimSpace(folderID) == "" {
		return errors.New("milky: group folder id is required")
	}
	gid, err := parseID(groupID, "group id")
	if err != nil {
		return err
	}
	return a.call(ctx, "delete_group_folder", map[string]any{"group_id": gid, "folder_id": folderID}, nil)
}

var (
	_ transport.GroupFileManager   = (*Adapter)(nil)
	_ transport.GroupFolderManager = (*Adapter)(nil)
	_ transport.GroupFileMover     = (*Adapter)(nil)
)
