// Package httpapi:数据库复制/同步端点(功能长在 /databases 页的复制页签)。
//
//	POST   /api/db-copies            创建复制(异步,返回 running 记录)
//	GET    /api/db-copies            复制对列表
//	GET    /api/db-copies/{id}       单条记录(轮询)
//	POST   /api/db-copies/{id}/sync  重新全量同步(清空目标库后按源库重建)
//	DELETE /api/db-copies/{id}       删除记录(不动目标库)
//
// 实例删除时级联清理引用该实例的复制记录(挂在既有 DELETE handler 上)。
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/dbcopy"
)

// 审计动作。
const (
	auditActionDBCopyCreate = "dbcopy.create"
	auditActionDBCopySync   = "dbcopy.sync"
	auditActionDBCopyDelete = "dbcopy.delete"
	auditTargetDBCopy       = "db_copy"
)

func writeDBCopyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, dbcopy.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "dbcopy_invalid_input", err.Error())
	case errors.Is(err, dbcopy.ErrEngineMismatch):
		writeError(w, http.StatusBadRequest, "dbcopy_engine_mismatch",
			withErrDetail("源与目标实例引擎不同,无法复制", err, dbcopy.ErrEngineMismatch))
	case errors.Is(err, dbcopy.ErrTargetExists):
		writeError(w, http.StatusConflict, "dbcopy_target_exists", "目标库已存在(可确认后覆盖)")
	case errors.Is(err, dbcopy.ErrNotFound):
		writeError(w, http.StatusNotFound, "dbcopy_not_found", "复制记录或实例不存在")
	case errors.Is(err, dbcopy.ErrBusy):
		writeError(w, http.StatusConflict, "dbcopy_busy", "源库或目标库正被其他复制/同步任务使用,请稍后再试")
	case errors.Is(err, dbcopy.ErrReadonly):
		writeError(w, http.StatusForbidden, "dbcopy_readonly", "目标实例处于只读模式,请先解锁再复制/同步")
	default:
		writeError(w, http.StatusInternalServerError, "dbcopy_internal", err.Error())
	}
}

func mountDBCopy(ar chi.Router, svc *dbcopy.Service, aud audit.Recorder) {
	ar.Get("/db-copies", makeDBCopyListHandler(svc))
	ar.Post("/db-copies", makeDBCopyCreateHandler(svc, aud))
	ar.Get("/db-copies/{id}", makeDBCopyGetHandler(svc))
	ar.Delete("/db-copies/{id}", makeDBCopyDeleteHandler(svc, aud))
	ar.Post("/db-copies/{id}/sync", makeDBCopySyncHandler(svc, aud))
}

func makeDBCopyListHandler(svc *dbcopy.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "dbcopy_unavailable", "复制服务未装配")
			return
		}
		jobs, err := svc.List(r.Context())
		if err != nil {
			writeDBCopyError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, jobs)
	}
}

func makeDBCopyGetHandler(svc *dbcopy.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "dbcopy_unavailable", "复制服务未装配")
			return
		}
		job, err := svc.Get(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeDBCopyError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, job)
	}
}

func makeDBCopyCreateHandler(svc *dbcopy.Service, aud audit.Recorder) http.HandlerFunc {
	type request struct {
		SourceInstanceID string   `json:"sourceInstanceId"`
		SourceDatabase   string   `json:"sourceDatabase"`
		TargetInstanceID string   `json:"targetInstanceId"`
		TargetDatabase   string   `json:"targetDatabase"`
		Tables           []string `json:"tables"`
		// Overwrite 目标库已存在时清空重建(前端危险确认后置 true)。
		Overwrite bool `json:"overwrite"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "dbcopy_unavailable", "复制服务未装配")
			return
		}
		var req request
		// 表清单可较长(大库勾选数千张表),上限放到 1 MiB(兄弟 handler 同款 MaxBytesReader 纪律)。
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "dbcopy_invalid_input", "请求体不是合法 JSON")
			return
		}
		job, err := svc.Create(r.Context(), dbcopy.CreateInput{
			SourceInstanceID: req.SourceInstanceID, SourceDatabase: req.SourceDatabase,
			TargetInstanceID: req.TargetInstanceID, TargetDatabase: req.TargetDatabase,
			Tables: req.Tables, Overwrite: req.Overwrite,
		})
		if err != nil {
			writeDBCopyError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionDBCopyCreate, TargetType: auditTargetDBCopy, TargetID: job.ID,
			Detail: map[string]any{
				"sourceInstanceId": job.SourceInstanceID, "sourceDatabase": job.SourceDatabase,
				"targetInstanceId": job.TargetInstanceID, "targetDatabase": job.TargetDatabase,
				"tables": len(job.Tables), "overwrite": req.Overwrite,
			},
			IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, job)
	}
}

func makeDBCopySyncHandler(svc *dbcopy.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "dbcopy_unavailable", "复制服务未装配")
			return
		}
		job, err := svc.Sync(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeDBCopyError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionDBCopySync, TargetType: auditTargetDBCopy, TargetID: job.ID,
			Detail: map[string]any{
				"sourceInstanceId": job.SourceInstanceID, "sourceDatabase": job.SourceDatabase,
				"targetInstanceId": job.TargetInstanceID, "targetDatabase": job.TargetDatabase,
			},
			IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, job)
	}
}

func makeDBCopyDeleteHandler(svc *dbcopy.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "dbcopy_unavailable", "复制服务未装配")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.Delete(r.Context(), id); err != nil {
			writeDBCopyError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionDBCopyDelete, TargetType: auditTargetDBCopy, TargetID: id,
			IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}
