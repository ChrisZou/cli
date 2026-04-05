// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package drive

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"

	"github.com/larksuite/cli/internal/output"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/shortcuts/common"
)

const maxDriveUploadFileSize = 20 * 1024 * 1024 // 20MB — threshold for single-request upload_all

var DriveUpload = common.Shortcut{
	Service:     "drive",
	Command:     "+upload",
	Description: "Upload a local file to Drive",
	Risk:        "write",
	Scopes:      []string{"drive:file:upload"},
	AuthTypes:   []string{"user", "bot"},
	Flags: []common.Flag{
		{Name: "file", Desc: "local file path (large files use multipart upload)", Required: true},
		{Name: "folder-token", Desc: "target folder token (default: root)"},
		{Name: "name", Desc: "uploaded file name (default: local file name)"},
	},
	DryRun: func(ctx context.Context, runtime *common.RuntimeContext) *common.DryRunAPI {
		filePath := runtime.Str("file")
		folderToken := runtime.Str("folder-token")
		name := runtime.Str("name")
		fileName := name
		if fileName == "" {
			fileName = filepath.Base(filePath)
		}
		return common.NewDryRunAPI().
			Desc("multipart/form-data upload (files >20MB use chunked upload)").
			POST("/open-apis/drive/v1/files/upload_all").
			Body(map[string]interface{}{
				"file_name":   fileName,
				"parent_type": "explorer",
				"parent_node": folderToken,
				"file":        "@" + filePath,
			})
	},
	Execute: func(ctx context.Context, runtime *common.RuntimeContext) error {
		filePath := runtime.Str("file")
		folderToken := runtime.Str("folder-token")
		name := runtime.Str("name")

		safeFilePath, err := validate.SafeInputPath(filePath)
		if err != nil {
			return output.ErrValidation("unsafe file path: %s", err)
		}
		filePath = safeFilePath

		fileName := name
		if fileName == "" {
			fileName = filepath.Base(filePath)
		}

		info, err := os.Stat(filePath)
		if err != nil {
			return output.ErrValidation("cannot read file: %s", err)
		}
		fileSize := info.Size()
		fileSizeValue, err := driveUploadSizeValue(fileSize)
		if err != nil {
			return err
		}

		var fileToken string
		if fileSize <= maxDriveUploadFileSize {
			fmt.Fprintf(runtime.IO().ErrOut, "Uploading: %s (%s)\n", fileName, common.FormatSize(fileSize))
			fileToken, err = uploadFileToDriveAll(runtime, filePath, fileName, folderToken, fileSize)
		} else {
			fmt.Fprintf(runtime.IO().ErrOut, "Uploading via multipart: %s (%s)\n", fileName, common.FormatSize(fileSize))
			fileToken, err = uploadFileToDriveMultipart(runtime, filePath, fileName, folderToken, fileSizeValue)
		}
		if err != nil {
			return err
		}

		runtime.Out(map[string]interface{}{
			"file_token": fileToken,
			"file_name":  fileName,
			"size":       fileSize,
		}, nil)
		return nil
	},
}

// uploadFileToDriveAll uploads a file ≤20MB in a single request.
func uploadFileToDriveAll(runtime *common.RuntimeContext, filePath, fileName, folderToken string, fileSize int64) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", output.ErrValidation("cannot read file: %s", err)
	}
	defer f.Close()

	fd := larkcore.NewFormdata()
	fd.AddField("file_name", fileName)
	fd.AddField("parent_type", "explorer")
	fd.AddField("parent_node", folderToken)
	fd.AddField("size", fmt.Sprintf("%d", fileSize))
	fd.AddFile("file", f)

	apiResp, err := runtime.DoAPI(&larkcore.ApiReq{
		HttpMethod: http.MethodPost,
		ApiPath:    "/open-apis/drive/v1/files/upload_all",
		Body:       fd,
	}, larkcore.WithFileUpload())
	if err != nil {
		return "", wrapDriveUploadRequestError(err, "upload failed")
	}

	data, err := parseDriveUploadResponse(apiResp, "upload failed")
	if err != nil {
		return "", err
	}
	return extractDriveUploadFileToken(data, "upload failed")
}

// uploadFileToDriveMultipart uploads a file >20MB using chunked upload:
// upload_prepare → upload_part (×N) → upload_finish.
func uploadFileToDriveMultipart(runtime *common.RuntimeContext, filePath, fileName, folderToken string, fileSize int) (string, error) {
	session, err := prepareDriveFileUpload(runtime, fileName, folderToken, fileSize)
	if err != nil {
		return "", err
	}

	fmt.Fprintf(runtime.IO().ErrOut, "Multipart upload initialized: %d chunks x %s\n", session.BlockNum, common.FormatSize(int64(session.BlockSize)))

	f, err := os.Open(filePath)
	if err != nil {
		return "", output.ErrValidation("cannot read file: %s", err)
	}
	defer f.Close()

	buffer := make([]byte, session.BlockSize)
	remaining := fileSize
	uploadedBlocks := 0
	for remaining > 0 {
		chunkSize := session.BlockSize
		if chunkSize > remaining {
			chunkSize = remaining
		}

		n, readErr := io.ReadFull(f, buffer[:chunkSize])
		if readErr != nil {
			return "", output.ErrValidation("cannot read file: %s", readErr)
		}

		fmt.Fprintf(runtime.IO().ErrOut, "Uploading chunk %d/%d (%s)\n", uploadedBlocks+1, session.BlockNum, common.FormatSize(int64(n)))
		if err = uploadDriveFilePart(runtime, session.UploadID, uploadedBlocks, buffer[:n]); err != nil {
			return "", err
		}

		remaining -= n
		uploadedBlocks++
	}

	if session.BlockNum > 0 && session.BlockNum != uploadedBlocks {
		return "", output.Errorf(output.ExitAPI, "api_error", "upload prepare mismatch: expected %d blocks, uploaded %d", session.BlockNum, uploadedBlocks)
	}

	return finishDriveFileUpload(runtime, session.UploadID, uploadedBlocks)
}

func prepareDriveFileUpload(runtime *common.RuntimeContext, fileName, folderToken string, fileSize int) (driveMultipartUploadSession, error) {
	data, err := runtime.CallAPI("POST", "/open-apis/drive/v1/files/upload_prepare", nil, map[string]interface{}{
		"file_name":   fileName,
		"parent_type": "explorer",
		"parent_node": folderToken,
		"size":        fileSize,
	})
	if err != nil {
		return driveMultipartUploadSession{}, err
	}

	session := driveMultipartUploadSession{
		UploadID:  common.GetString(data, "upload_id"),
		BlockSize: int(common.GetFloat(data, "block_size")),
		BlockNum:  int(common.GetFloat(data, "block_num")),
	}
	if session.UploadID == "" {
		return driveMultipartUploadSession{}, output.Errorf(output.ExitAPI, "api_error", "upload prepare failed: no upload_id returned")
	}
	if session.BlockSize <= 0 {
		return driveMultipartUploadSession{}, output.Errorf(output.ExitAPI, "api_error", "upload prepare failed: invalid block_size returned")
	}
	if session.BlockNum <= 0 {
		return driveMultipartUploadSession{}, output.Errorf(output.ExitAPI, "api_error", "upload prepare failed: invalid block_num returned")
	}
	return session, nil
}

func uploadDriveFilePart(runtime *common.RuntimeContext, uploadID string, seq int, chunk []byte) error {
	fd := larkcore.NewFormdata()
	fd.AddField("upload_id", uploadID)
	fd.AddField("seq", seq)
	fd.AddField("size", len(chunk))
	fd.AddFile("file", bytes.NewReader(chunk))

	apiResp, err := runtime.DoAPI(&larkcore.ApiReq{
		HttpMethod: http.MethodPost,
		ApiPath:    "/open-apis/drive/v1/files/upload_part",
		Body:       fd,
	}, larkcore.WithFileUpload())
	if err != nil {
		return wrapDriveUploadRequestError(err, "upload part failed")
	}

	_, err = parseDriveUploadResponse(apiResp, "upload part failed")
	return err
}

func finishDriveFileUpload(runtime *common.RuntimeContext, uploadID string, blockNum int) (string, error) {
	data, err := runtime.CallAPI("POST", "/open-apis/drive/v1/files/upload_finish", nil, map[string]interface{}{
		"upload_id": uploadID,
		"block_num": blockNum,
	})
	if err != nil {
		return "", err
	}
	return extractDriveUploadFileToken(data, "upload finish failed")
}
