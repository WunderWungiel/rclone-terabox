package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// ErrBadCookie is returned (wrapped) when Terabox rejects the session
// and it can't be recovered.
var ErrBadCookie = errors.New("terabox: cookie rejected")

// Envelope holds the error fields every Terabox JSON answer may carry.
type Envelope struct {
	Errno     *int `json:"errno"`
	ErrorCode *int `json:"error_code"`
}

// Code returns errno if present, else error_code, else 0.
func (e Envelope) Code() int {
	switch {
	case e.Errno != nil:
		return *e.Errno
	case e.ErrorCode != nil:
		return *e.ErrorCode
	}
	return 0
}

// Error is a failed Terabox API call: a non-zero errno, or a non-2xx
// HTTP status.
type Error struct {
	Errno   int
	Status  int
	Message string
	Header  http.Header
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.Errno == 0 {
		if e.Message != "" {
			return fmt.Sprintf("terabox: HTTP %d: %s", e.Status, e.Message)
		}
		return fmt.Sprintf("terabox: HTTP %d %s", e.Status, http.StatusText(e.Status))
	}
	desc := e.Message
	if desc == "" {
		desc = Description(e.Errno)
	}
	return fmt.Sprintf("terabox: %s (errno %d)", desc, e.Errno)
}

// Description returns the known meaning of errno, or "unknown error".
func Description(errno int) string {
	if desc := errorDescriptions[errno]; desc != "" {
		return desc
	}
	return "unknown error"
}

// Error classes, from the probe (docs/terabox.md, D1, D2, D13).
var (
	retryableErrnos  = []int{31034, 31080, 36001, 36012, 36031, 9001}
	rateLimitErrnos  = []int{31034}
	staleTokenErrnos = []int{4000023, 450016}
)

// IsRetryable reports whether errno is a transient server error.
func IsRetryable(code int) bool { return slices.Contains(retryableErrnos, code) }

// IsRateLimit reports whether errno says the calls are too frequent.
// Rate-limit errnos are also retryable.
func IsRateLimit(code int) bool { return slices.Contains(rateLimitErrnos, code) }

// IsStaleToken reports whether errno says the jsToken is missing or
// stale.
func IsStaleToken(code int) bool { return slices.Contains(staleTokenErrnos, code) }

// IsBadCookie reports whether e says the session cookie was rejected:
// errno 104, or -6 without a Url-Domain-Prefix header (with the header,
// -6 means the account lives on another host).
func IsBadCookie(e *Error) bool {
	switch e.Errno {
	case 104:
		return true
	case -6:
		return e.Header.Get("Url-Domain-Prefix") == ""
	}
	return false
}

// errorDescriptions maps errno values to messages (from the web client).
var errorDescriptions = map[int]string{
	2:       "Required parameters are missing.",
	105:     "External link error",
	100001:  "The client_id or client_secret parameter is invalid.",
	100002:  "The code is invalid (invalid or expired code).",
	200001:  "Unsupported authorization type grant_type.",
	200002:  "Invalid access_token.",
	200003:  "The access_token has expired.",
	200004:  "Invalid refresh_token.",
	200005:  "The refresh_token has expired.",
	300001:  "The frequency of exchanging the code for the access_token is too high.",
	400001:  "The user has not yet completed the authorization operation for the device_code (the error code of the device code mode).",
	500001:  "Internal service exception.",
	-7:      "Invalid file name",
	-8:      "The file already exists",
	-9:      "The file doesn't exist or request parameter spd is incorrect.",
	-12:     "Error in extraction code",
	-1:      "User name or password verification failed",
	-2:      "Back up",
	-4:      "Unknown error",
	-5:      "Unknown error",
	-6:      "Failed to login, please try again later",
	-10:     "Your space is insufficient",
	-11:     "The parent directory does not exist",
	-14:     "The account has been initialized",
	-13:     "The device has been bonded",
	-19:     "Please enter the verification code",
	-21:     "Cannot operate preference files",
	-22:     "Shared files cannot be renamed or moved",
	-23:     "Failed to operate database, please contact the administrator",
	-24:     "The files to cancel contain some that are not allowed to cancel",
	-25:     "Not beta user",
	-26:     "Invalid invitation code",
	-32:     "Your space is insufficient",
	1:       "System Error",
	3:       "No more than 100 files at a time",
	4:       "New file name error ",
	5:       "Illegal target directory",
	7:       "Illegal NS or no access",
	8:       "Illegal ID or no access",
	9:       "Failed to apply for the key",
	10:      "Unsuccessful superfile",
	11:      "Illegal user ID (or user name) or no access ",
	12:      "Some files already exist in target directory",
	15:      "Operation failed",
	58:      "Size of upload file more than allowed free plan limit (4GB)", // original message Upload single file vip limit
	102:     "Unable to access the directory",
	103:     "Incorrect password",
	104:     "Invalid cookie",
	111:     "You currently have unfinished tasks, please operate after completion",
	121:     "The number of files exceeds the limit, please delete your files until the number is below 5 million",
	132:     "Verify your identity to operate the files",
	141:     "Internal Error",
	142:     "You have been removed from this Shared Folder, thus you cannot continue",
	301:     "Other request error",
	501:     "Illegal format of the LIST",
	618:     "Failed request",
	619:     "PCS returns an error code",
	600:     "json error",
	601:     "Incorrect exception",
	617:     "Other error",
	211:     "Unable to access or being banned",
	407:     "Internal error",
	31080:   "Server error, please try again later",
	31021:   "Unable to access network, please check the network or try again later",
	31075:   "No more than 999 files at a time, please reduce the number",
	31116:   "Your space is insufficient",
	31401:   "The selected file will be canceled from the shared folder after it is moved, and the members cannot view it. Are you sure to continue?",
	31034:   "The frequency of operation is too soon, please try again later",
	36009:   "Insufficient user space",
	36010:   "The file doesn't exist",
	36012:   "Operation timed out, please try again later",
	36013:   "Cannot download, too many tasks are downloaded at the same time",
	36014:   "The storage path has been used",
	36016:   "Task deleted",
	36017:   "Task completed",
	36019:   "The task is being processed",
	36018:   "Failed to resolve，the torrent file is corrupted",
	36020:   "The task address doesn't exist",
	36021:   "A normal user can download 1 task at a time! Y You can download more by subscribing the offline download package",
	36023:   "A normal user can complete 5 offline downloading tasks only per month! You can download more by subscribing the offline download package",
	36022:   "Cannot download, too many tasks are downloaded at the same time",
	36024:   "The number of downloads in this month has reached the limit",
	36025:   "Expired link",
	36026:   "Link format error",
	36028:   "Unable to access relevant information",
	36027:   "Link format error",
	36031:   "Network busy, please try again later",
	36001:   "Network busy, please try again later",
	36032:   "Cannot download the offline files because they contain illegal contents",
	9000:    "TeraBox is not yet available in vm area",
	36038:   "Download is unavailable as requested by the copyright owner",
	9001:    "A Server Error has occurred, please try again later",
	9002:    "The frequency of complaint is too fast, please try again later",
	10019:   "Format Error",
	10013:   "You currently have unfinished tasks, please operate after completion",
	10014:   "No importable credentials detected",
	31208:   "content_type is not exists",
	31299:   "Size of superfile2 first part should not be smaller than 4MB",
	4000023: "need verify (jsToken expired)",
	450016:  "need verify",
}
