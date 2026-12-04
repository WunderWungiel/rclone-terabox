// Package api provides types used by the Terabox web API.
//
// The error fields (errno / error_code) of each answer are decoded
// separately into an Envelope, so the types here carry only data.
package api

// Item is a file or directory as returned by list and filemetas.
type Item struct {
	ID                 uint64 `json:"fs_id"`
	Name               string `json:"server_filename"`
	Path               string `json:"path"`
	MD5                string `json:"md5"`
	Size               int64  `json:"size"`
	Category           int    `json:"category"`
	Isdir              int    `json:"isdir"`
	Share              int    `json:"share"`
	ServerCreateTime   int64  `json:"server_ctime"`
	ServerModifiedTime int64  `json:"server_mtime"`
	LocalMtime         int64  `json:"local_mtime"`
	DownloadLink       string `json:"dlink,omitempty"`
}

// ResponseItemInfo is the answer of /api/filemetas.
type ResponseItemInfo struct {
	List []*struct {
		Errno int `json:"errno"`
		Item
	} `json:"info"`
}

// ResponseList is the answer of /api/list.
type ResponseList struct {
	List []*Item `json:"list"`
}

// OperationalItem is one entry of a filemanager filelist.
type OperationalItem struct {
	Path        string `json:"path"`
	Destination string `json:"dest,omitempty"`
	NewName     string `json:"newname,omitempty"`
	OnDuplicate string `json:"ondup,omitempty"` // "overwrite" or "newcopy"
}

// ResponseOperational is the answer of /api/filemanager.
type ResponseOperational struct {
	Info []struct {
		Errno int    `json:"errno"`
		Path  string `json:"path"`
	} `json:"info"`
	TaskID int64 `json:"taskid"`
}

// ResponseTask is the answer of /share/taskquery.
type ResponseTask struct {
	List []struct {
		ErrorCode int `json:"error_code"`
	} `json:"list"`
	Status    string `json:"status"` // "running", "failed", "success"
	TaskErrno int    `json:"task_errno"`
}

// ResponseDownload is the answer of /api/download.
type ResponseDownload struct {
	DownloadLink []struct {
		ID  string `json:"fs_id"`
		URL string `json:"dlink"`
	} `json:"dlink"`
	FileInfo struct {
		Size int64  `json:"size"`
		Name string `json:"filename"`
	} `json:"file_info"`
}

// ResponseHomeInfo is the answer of /api/home/info (download sign).
type ResponseHomeInfo struct {
	Data struct {
		Sign1     string `json:"sign1"`
		Sign3     string `json:"sign3"`
		Timestamp int64  `json:"timestamp"`
	} `json:"data"`
}

// ResponseQuota is the answer of /api/quota.
type ResponseQuota struct {
	Total      int64 `json:"total"`
	Used       int64 `json:"used"`
	Free       int64 `json:"free"`
	Expire     bool  `json:"expire"`
	SboxUsed   int64 `json:"sbox_used"`
	ServerTime int64 `json:"server_time"`
}

// ResponseFileLocateUpload is the answer of locateupload.
type ResponseFileLocateUpload struct {
	Host   string `json:"host"`
	Expire int64  `json:"expire"`
}

// ResponsePrecreate is the answer of /api/precreate.
type ResponsePrecreate struct {
	UploadID  string  `json:"uploadid"`
	Type      int     `json:"return_type"`
	Path      string  `json:"path"`
	BlockList []int64 `json:"block_list"`
}

// ResponseUploadedChunk is the answer of superfile2 upload.
type ResponseUploadedChunk struct {
	UploadID string `json:"uploadid"`
	PartSeq  int    `json:"partseq"`
	MD5      string `json:"md5"`
}

// ResponseCreate is the answer of /api/create. It carries the new
// item's fields (fs_id, path, md5, size, ...) plus its file name.
type ResponseCreate struct {
	Item
	FileName string `json:"filename"`
}

// ResponseUser is the answer of membership/proxy/user.
type ResponseUser struct {
	Data struct {
		MemberInfo struct {
			IsVIP      int64 `json:"is_vip"`
			VIPLeftSec int64 `json:"vip_left_time"`
		} `json:"member_info"`
	} `json:"data"`
}
