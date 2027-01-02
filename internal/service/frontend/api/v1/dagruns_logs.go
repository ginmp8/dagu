// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"archive/zip"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dagucloud/dagu/v3/api/v1"
	"github.com/dagucloud/dagu/v3/internal/cmn/fileutil"
	"github.com/dagucloud/dagu/v3/internal/cmn/logger"
	"github.com/dagucloud/dagu/v3/internal/cmn/logger/tag"
	"github.com/dagucloud/dagu/v3/internal/cmn/logpath"
	"github.com/dagucloud/dagu/v3/internal/dagrun"
	"github.com/dagucloud/dagu/v3/internal/ir"
	"github.com/go-chi/chi/v5/middleware"
)

const (
	stepLogArchiveContentType = "application/zip"
	stepLogFormContentType    = "application/x-www-form-urlencoded"
	stepLogChildrenDir        = "children"
)

type stepLogArchiveResponse struct {
	ctx     context.Context
	status  *ir.DAGRunStatus
	openLog func(context.Context, string) (io.ReadCloser, error)
	// readSubRun reads the status of a child run by its ID. It returns nil for
	// one that the archive leaves out. A nil func leaves out all of them.
	readSubRun func(context.Context, string) (*ir.DAGRunStatus, error)
	filename   string
}

func (r *stepLogArchiveResponse) VisitDownloadDAGRunStepLogsResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *stepLogArchiveResponse) VisitDownloadSubDAGRunStepLogsResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *stepLogArchiveResponse) writeTo(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", stepLogArchiveContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", r.filename))
	w.WriteHeader(http.StatusOK)
	if err := r.writeArchive(w); err != nil {
		logger.Error(r.ctx, "Failed to stream step log archive", tag.Error(err))
		// Headers are committed; abort instead of appending JSON or finalizing a partial ZIP.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (r *stepLogArchiveResponse) writeArchive(w io.Writer) error {
	archive := zip.NewWriter(w)
	if err := r.writeRun(archive, "", r.status, []string{r.status.DAGRunID}); err != nil {
		return err
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	return archive.Close()
}

// writeRun adds the step logs of a run under prefix, which is empty or ends
// with a slash. lineage has the run IDs from the requested run down to this one.
func (r *stepLogArchiveResponse) writeRun(archive *zip.Writer, prefix string, status *ir.DAGRunStatus, lineage []string) error {
	siblings := runStepNames(status)
	for i, node := range status.NodesInRunOrder() {
		if node == nil {
			continue
		}
		directory := fmt.Sprintf("%s%03d-%s", prefix, i+1, fileutil.SafeName(node.Step.Name))
		for _, stream := range []struct{ name, path string }{
			{"stdout", node.Stdout}, {"stderr", node.Stderr},
		} {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			if stream.path == "" {
				continue
			}
			reader, err := r.openLog(r.ctx, stream.path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			entry, err := archive.Create(directory + "/" + stream.name + ".log")
			if err == nil {
				_, err = io.Copy(entry, reader)
			}
			closeErr := reader.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
		if node.Step.ExecutorConfig.Type == ir.ExecutorTypeForeach {
			if err := r.writeForeachDir(archive, directory, foreachStepDir(foreachStep{Node: node, siblings: siblings})); err != nil {
				return err
			}
		}
		if err := r.writeSubRuns(archive, directory, node, lineage); err != nil {
			return err
		}
	}
	return nil
}

// writeSubRuns adds the step logs of a step's child runs, those of its earlier
// executions included, each under <directory>/children/<position>-<name>/.
// Positions follow the order in which the API lists the child runs.
func (r *stepLogArchiveResponse) writeSubRuns(archive *zip.Writer, directory string, node *ir.Node, lineage []string) error {
	// The runs that dag.enqueue queues are no child runs.
	if r.readSubRun == nil || node.Step.ExecutorConfig.Type == ir.ExecutorTypeDAGEnqueue {
		return nil
	}
	// A repeated action lists the same child run once for each execution.
	seen := make(map[string]struct{})
	for i, subRun := range slices.Concat(node.SubRuns, node.EarlierSubRuns()) {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if _, ok := seen[subRun.DAGRunID]; ok {
			continue
		}
		seen[subRun.DAGRunID] = struct{}{}
		// Only corrupt data makes a run its own descendant. The archive has to
		// end even then.
		if slices.Contains(lineage, subRun.DAGRunID) {
			continue
		}
		status, err := r.readSubRun(r.ctx, subRun.DAGRunID)
		if err != nil {
			return err
		}
		if status == nil {
			continue
		}
		name := cmp.Or(subRun.Node, status.Name)
		prefix := fmt.Sprintf("%s/%s/%03d-%s/", directory, stepLogChildrenDir, i+1, fileutil.SafeName(name))
		if err := r.writeRun(archive, prefix, status, append(lineage, subRun.DAGRunID)); err != nil {
			return err
		}
	}
	return nil
}

// writeForeachDir adds a foreach step's item records and body logs under
// <directory>/foreach/, keeping their layout on disk.
func (r *stepLogArchiveResponse) writeForeachDir(archive *zip.Writer, directory, stepDir string) error {
	if stepDir == "" {
		return nil
	}
	return filepath.WalkDir(stepDir, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(stepDir, path)
		if err != nil {
			return err
		}
		reader, err := r.openLog(r.ctx, path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		file, err := archive.Create(directory + "/" + logpath.ForeachLogDirName + "/" + filepath.ToSlash(rel))
		if err == nil {
			_, err = io.Copy(file, reader)
		}
		closeErr := reader.Close()
		if err != nil {
			return err
		}
		return closeErr
	})
}

// subRunStatusReader returns how a step log archive reads the child runs that
// root stores. One that is missing, that has no status yet, or that the caller
// cannot see reads as nil. The reads bypass the status cache, so that a large
// run does not push other runs out of it.
func (a *API) subRunStatusReader(root ir.DAGRunRef) func(context.Context, string) (*ir.DAGRunStatus, error) {
	return func(ctx context.Context, dagRunID string) (*ir.DAGRunStatus, error) {
		var status *ir.DAGRunStatus
		attempt, err := a.dagRunRepository.FindSubAttempt(ctx, root, dagRunID)
		if err == nil {
			status, err = attempt.ReadStatusUncached(ctx)
		}
		switch {
		case isDAGRunLookupNotFound(err), errors.Is(err, dagrun.ErrNoStatusData), errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("failed to read child run %s: %w", dagRunID, err)
		case !a.canAccessWorkspace(ctx, statusWorkspaceName(status)):
			return nil, nil
		}
		return status, nil
	}
}

// logFileResponse streams one log file as a text attachment and closes it afterwards.
type logFileResponse struct {
	ctx      context.Context
	reader   io.ReadCloser
	filename string
}

func (r *logFileResponse) VisitDownloadDAGRunLogResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *logFileResponse) VisitDownloadDAGRunStepLogResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *logFileResponse) VisitDownloadSubDAGRunLogResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *logFileResponse) VisitDownloadSubDAGRunStepLogResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *logFileResponse) VisitDownloadDAGRunForeachStepLogResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *logFileResponse) VisitDownloadSubDAGRunForeachStepLogResponse(w http.ResponseWriter) error {
	return r.writeTo(w)
}

func (r *logFileResponse) writeTo(w http.ResponseWriter) error {
	defer func() { _ = r.reader.Close() }()
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", r.filename))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, r.reader); err != nil {
		logger.Error(r.ctx, "Failed to stream log download", tag.Error(err))
		// Headers are committed; abort so clients cannot mistake a partial log for a complete one.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func isStepLogDownload(r *http.Request, apiBasePath string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return false
	}
	suffix, ok := strings.CutPrefix(r.URL.Path, strings.TrimRight(apiBasePath, "/")+"/dag-runs/")
	if !ok {
		return false
	}
	parts := strings.Split(suffix, "/")
	return (len(parts) == 5 && strings.Join(parts[2:], "/") == "steps/log/download") ||
		(len(parts) == 7 && parts[2] == "sub-dag-runs" && strings.Join(parts[4:], "/") == "steps/log/download")
}

// streamsResponse matches requests whose response streams with no total
// time limit: downloads, node event streams, and the screens of workers.
func streamsResponse(r *http.Request, apiBasePath string) bool {
	return isDownload(r, apiBasePath) || isNodeEventStream(r, apiBasePath) || isScreenStream(r, apiBasePath)
}

// isDownload matches the downloads whose size has no small bound: logs,
// artifacts, and skill ZIPs.
func isDownload(r *http.Request, apiBasePath string) bool {
	return isLogDownload(r, apiBasePath) || isArtifactDownload(r, apiBasePath) || isSkillDownload(r, apiBasePath)
}

// isArtifactDownload matches the artifact downloads of runs and sub-runs.
func isArtifactDownload(r *http.Request, apiBasePath string) bool {
	suffix, ok := strings.CutPrefix(r.URL.Path, strings.TrimRight(apiBasePath, "/")+"/dag-runs/")
	return ok && r.Method == http.MethodGet && strings.HasSuffix(suffix, "/artifacts/download")
}

// isLogDownload matches scheduler, step, and all-step log downloads.
func isLogDownload(r *http.Request, apiBasePath string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return false
	}
	suffix, ok := strings.CutPrefix(r.URL.Path, strings.TrimRight(apiBasePath, "/")+"/dag-runs/")
	return ok && strings.HasSuffix(suffix, "/log/download")
}

func logDownloadDeadline(apiBasePath string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if streamsResponse(r, apiBasePath) {
				if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
					logger.Error(r.Context(), "Failed to clear streamed response deadline", tag.Error(err))
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// stepLogFormResponse preserves the GET response contract for browser form downloads.
type stepLogFormResponse func(http.ResponseWriter) error

func (r stepLogFormResponse) VisitDownloadDAGRunStepLogsFormResponse(w http.ResponseWriter) error {
	return r(w)
}

func (r stepLogFormResponse) VisitDownloadSubDAGRunStepLogsFormResponse(w http.ResponseWriter) error {
	return r(w)
}

func (a *API) DownloadDAGRunStepLogsForm(ctx context.Context, request api.DownloadDAGRunStepLogsFormRequestObject) (api.DownloadDAGRunStepLogsFormResponseObject, error) {
	response, err := a.DownloadDAGRunStepLogs(ctx, api.DownloadDAGRunStepLogsRequestObject{
		Name: request.Name, DagRunId: request.DagRunId, Params: api.DownloadDAGRunStepLogsParams(request.Params),
	})
	if err != nil {
		return nil, err
	}
	return stepLogFormResponse(response.VisitDownloadDAGRunStepLogsResponse), nil
}

func (a *API) DownloadSubDAGRunStepLogsForm(ctx context.Context, request api.DownloadSubDAGRunStepLogsFormRequestObject) (api.DownloadSubDAGRunStepLogsFormResponseObject, error) {
	response, err := a.DownloadSubDAGRunStepLogs(ctx, api.DownloadSubDAGRunStepLogsRequestObject{
		Name: request.Name, DagRunId: request.DagRunId, SubDAGRunId: request.SubDAGRunId,
		Params: api.DownloadSubDAGRunStepLogsParams(request.Params),
	})
	if err != nil {
		return nil, err
	}
	return stepLogFormResponse(response.VisitDownloadSubDAGRunStepLogsResponse), nil
}

func stepLogDownloadFormAuth(apiBasePath string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && isStepLogDownload(r, apiBasePath) {
				mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if err != nil || mediaType != stepLogFormContentType {
					WriteErrorResponse(w, &Error{HTTPStatus: http.StatusUnsupportedMediaType, Code: api.ErrorCodeBadRequest, Message: "Expected a URL-encoded download form"})
					return
				}
				if err := r.ParseForm(); err != nil {
					WriteErrorResponse(w, &Error{HTTPStatus: http.StatusBadRequest, Code: api.ErrorCodeBadRequest, Message: "Invalid download form"})
					return
				}
				if r.Header.Get("Authorization") == "" {
					if token := r.PostForm.Get("token"); token != "" {
						r.Header.Set("Authorization", "Bearer "+token)
					}
				}
				// OpenAPI validation still needs the form body after authentication.
				body := r.PostForm.Encode()
				r.Body = io.NopCloser(strings.NewReader(body))
				r.ContentLength = int64(len(body))
				writer := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
				next.ServeHTTP(writer, r)
				// Native downloads need a visible error instead of an empty new tab.
				if writer.Status() == http.StatusUnauthorized && writer.BytesWritten() == 0 {
					_, _ = io.WriteString(writer, "Unauthorized\n")
				}
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
