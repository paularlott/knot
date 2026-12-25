package api

import (
	"fmt"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/util/audit"
	"net/http"
	"strings"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

type ReadFileRequest struct {
	Path   string `json:"path" msgpack:"path"`
	Offset int    `json:"offset,omitempty" msgpack:"offset,omitempty"` // 1-based line number to start at (0/absent = from beginning)
	Limit  int    `json:"limit,omitempty" msgpack:"limit,omitempty"`   // max lines to return (0/absent = no limit)
	// ByteLength, when set, reads that many bytes from ByteOffset rather
	// than the whole file (at most 8 MB), and returns the file's size,
	// mtime and permission bits; offset and limit don't apply.
	ByteOffset int64 `json:"byte_offset,omitempty" msgpack:"byte_offset,omitempty"`
	ByteLength int64 `json:"byte_length,omitempty" msgpack:"byte_length,omitempty"`
}

type ReadFileResponse struct {
	Success    bool   `json:"success" msgpack:"success"`
	Content    string `json:"content,omitempty" msgpack:"content,omitempty"`
	Size       int    `json:"size,omitempty" msgpack:"size,omitempty"`
	TotalLines int    `json:"total_lines,omitempty" msgpack:"total_lines,omitempty"` // total lines in the file (only when offset/limit used)
	Offset     int    `json:"offset,omitempty" msgpack:"offset,omitempty"`           // applied offset (1-based, only when offset/limit used)
	Limit      int    `json:"limit,omitempty" msgpack:"limit,omitempty"`             // applied limit (only when offset/limit used)
	Error      string `json:"error,omitempty" msgpack:"error,omitempty"`
	// Set for a byte range read. Data carries the bytes, which a string
	// can't in JSON (base64 there, raw in msgpack); Content stays empty.
	// Ranged tells a client the server read a range, as one too old to
	// would have returned the whole file in Content.
	Ranged   bool   `json:"ranged,omitempty" msgpack:"ranged,omitempty"`
	Data     []byte `json:"data,omitempty" msgpack:"data,omitempty"`
	FileSize int64  `json:"file_size,omitempty" msgpack:"file_size,omitempty"`
	MtimeNs  int64  `json:"mtime_ns,omitempty" msgpack:"mtime_ns,omitempty"`
	FilePerm uint32 `json:"file_perm,omitempty" msgpack:"file_perm,omitempty"`
}

type WriteFileRequest struct {
	Path    string `json:"path" msgpack:"path"`
	Content string `json:"content" msgpack:"content"`
	Mode    string `json:"mode,omitempty" msgpack:"mode,omitempty"`

	// SymlinkTarget, when set, creates a symlink at Path pointing to this
	// target instead of writing content. Used by knot mirror for symlinks.
	SymlinkTarget string `json:"symlink_target,omitempty" msgpack:"symlink_target,omitempty"`

	// RenameFrom, with Mode "rename", is the file moved to Path. Used by
	// knot mirror to put a large upload in place in one step.
	RenameFrom string `json:"rename_from,omitempty" msgpack:"rename_from,omitempty"`

	// Sync metadata (optional). When set, the agent applies them after the
	// write so the destination file matches the source's mtime and permission
	// bits — used by knot sync tools (copy --recursive, watch).
	MtimeNs  int64  `json:"mtime_ns,omitempty" msgpack:"mtime_ns,omitempty"`
	FilePerm uint32 `json:"file_perm,omitempty" msgpack:"file_perm,omitempty"`
}

type WriteFileResponse struct {
	Success      bool   `json:"success" msgpack:"success"`
	BytesWritten int    `json:"bytes_written,omitempty" msgpack:"bytes_written,omitempty"`
	Error        string `json:"error,omitempty" msgpack:"error,omitempty"`
}

// auditSpaceFileOp records a file operation against a space when
// server.audit.file_operations is enabled. The space lookup happens only when
// auditing is on. Paths and byte counts only — file contents never enter the
// audit trail.
func auditSpaceFileOp(r *http.Request, op, path string, success bool, size int64) {
	auditSpaceFileOpFrom(r, op, "", path, success, size)
}

// auditSpaceFileOpFrom is auditSpaceFileOp for an operation with a source
// path too, such as a rename; from is left out when empty.
func auditSpaceFileOpFrom(r *http.Request, op, from, path string, success bool, size int64) {
	cfg := config.GetServerConfig()
	if cfg == nil || !cfg.Audit.FileOperations {
		return
	}
	user, _ := r.Context().Value("user").(*model.User)
	if user == nil {
		return
	}
	db := database.GetInstance()
	space, err := db.GetSpace(r.PathValue("space_id"))
	if err != nil || space == nil {
		return
	}
	props := map[string]interface{}{
		"space_id":   space.Id,
		"space_name": space.Name,
		"template":   auditTemplateName(db, space),
		"op":         op,
		"path":       path,
		"success":    success,
	}
	if size >= 0 {
		props["size"] = size
	}
	what := path
	if from != "" {
		props["from"] = from
		what = from + " to " + path
	}
	audit.LogWithRequest(r, user.Username, model.AuditActorTypeUser, model.AuditEventSpaceFileOp,
		fmt.Sprintf("%s %s in space %s", op, what, space.Name), &props)
}

func HandleReadSpaceFile(w http.ResponseWriter, r *http.Request) {
	// The agent may take minutes over a large file or tree.
	rest.NoDeadlines(w)
	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	var req ReadFileRequest
	if err := rest.DecodeRequestBody(w, r, &req); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid request body"})
		return
	}

	if req.Path == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "path is required"})
		return
	}

	db := database.GetInstance()
	var space *model.Space
	var err error
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Space not found"})
		return
	}
	spaceId = space.Id

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: "Failed to get template"})
		return
	}

	if !template.WithRunCommand {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "File operations are not allowed in this space"})
		return
	}

	if space.UserId != user.Id && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to read files in this space"})
		return
	}

	if !space.IsDeployed {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Space is not running"})
		return
	}

	session, _ := agent_server.WaitForSession(r.Context(), space)
	if session == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Agent session not found for space"})
		return
	}

	copyCmd := &msg.CopyFileMessage{
		SourcePath: req.Path,
		Direction:  "from_space",
		Workdir:    "",
		ByteOffset: req.ByteOffset,
		ByteLength: req.ByteLength,
	}

	responseChannel, err := session.SendCopyFile(copyCmd)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: fmt.Sprintf("Failed to send read file command to agent: %v", err)})
		return
	}

	response, waitErr := awaitAgent(r.Context(), responseChannel)
	if waitErr != nil {
		rest.WriteResponse(http.StatusGatewayTimeout, w, r, ErrorResponse{Error: "Request ended before the agent replied: " + waitErr.Error()})
		return
	}
	if response == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "No response from agent"})
		return
	}

	result := ReadFileResponse{
		Success: response.Success,
	}

	if !response.Success {
		result.Error = response.Error
	} else if req.ByteLength > 0 {
		if !response.Ranged {
			result.Success = false
			result.Error = "the space's agent can't read part of a file; restart the space to update it"
		} else {
			result.Ranged = true
			result.Data = response.Content
			result.Size = len(response.Content)
			result.FileSize = response.FileSize
			result.MtimeNs = response.MtimeNs
			result.FilePerm = response.FilePerm
		}
	} else {
		content := string(response.Content)
		// Apply 1-based line offset/limit when requested. Offset/limit of 0
		// (or absent) means "not set", preserving the whole-file default.
		if req.Offset > 0 || req.Limit > 0 {
			content, result.TotalLines = sliceLines(content, req.Offset, req.Limit)
			result.Offset = req.Offset
			result.Limit = req.Limit
		}
		result.Content = content
		result.Size = len(content)
	}

	if result.Success {
		auditSpaceFileOp(r, "read", req.Path, true, int64(result.Size))
	} else {
		auditSpaceFileOp(r, "read", req.Path, false, -1)
	}

	rest.WriteResponse(http.StatusOK, w, r, result)
}

// sliceLines extracts a 1-based line range from content. offset is 1-based
// (offset=1 or 0 = start at first line); limit is the max number of lines
// (0 = no limit). The returned totalLines is the file's total line count
// (excluding the trailing-newline artifact) so callers can page through.
func sliceLines(content string, offset, limit int) (sliced string, totalLines int) {
	lines := strings.Split(content, "\n")
	// Drop the trailing "" that Split produces when the file ends with "\n"
	// so the line count matches what an editor shows.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	totalLines = len(lines)

	start := 0
	if offset > 1 {
		start = offset - 1
		if start > totalLines {
			start = totalLines
		}
	}
	end := totalLines
	if limit > 0 {
		end = start + limit
		if end > totalLines {
			end = totalLines
		}
	}
	return strings.Join(lines[start:end], "\n"), totalLines
}

func HandleWriteSpaceFile(w http.ResponseWriter, r *http.Request) {
	// The agent may take minutes over a large file or tree.
	rest.NoDeadlines(w)
	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	var req WriteFileRequest
	if err := rest.DecodeRequestBody(w, r, &req); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid request body"})
		return
	}

	if req.Path == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "path is required"})
		return
	}

	switch req.Mode {
	case "", "overwrite", "append", "prepend", "mkdir", "chmod":
	case "rename":
		if req.RenameFrom == "" {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "rename_from is required"})
			return
		}
	default:
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "invalid mode: " + req.Mode})
		return
	}

	db := database.GetInstance()
	var space *model.Space
	var err error
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Space not found"})
		return
	}
	spaceId = space.Id

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: "Failed to get template"})
		return
	}

	if !template.WithRunCommand {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "File operations are not allowed in this space"})
		return
	}

	if space.UserId != user.Id && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to write files in this space"})
		return
	}

	if !space.IsDeployed {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Space is not running"})
		return
	}

	session, _ := agent_server.WaitForSession(r.Context(), space)
	if session == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Agent session not found for space"})
		return
	}

	copyCmd := &msg.CopyFileMessage{
		DestPath:      req.Path,
		Content:       []byte(req.Content),
		Direction:     "to_space",
		Workdir:       "",
		Mode:          req.Mode,
		MtimeNs:       req.MtimeNs,
		FilePerm:      req.FilePerm,
		SymlinkTarget: req.SymlinkTarget,
		RenameFrom:    req.RenameFrom,
	}

	responseChannel, err := session.SendCopyFile(copyCmd)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: fmt.Sprintf("Failed to send write file command to agent: %v", err)})
		return
	}

	response, waitErr := awaitAgent(r.Context(), responseChannel)
	if waitErr != nil {
		rest.WriteResponse(http.StatusGatewayTimeout, w, r, ErrorResponse{Error: "Request ended before the agent replied: " + waitErr.Error()})
		return
	}
	if response == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "No response from agent"})
		return
	}

	result := WriteFileResponse{
		Success: response.Success,
	}

	op := "write"
	if req.Mode == "mkdir" || req.Mode == "chmod" || req.Mode == "rename" {
		op = req.Mode
	}
	if !response.Success {
		result.Error = response.Error
		auditSpaceFileOpFrom(r, op, req.RenameFrom, req.Path, false, -1)
	} else {
		result.BytesWritten = len(req.Content)
		auditSpaceFileOpFrom(r, op, req.RenameFrom, req.Path, true, int64(result.BytesWritten))
	}

	rest.WriteResponse(http.StatusOK, w, r, result)
}
