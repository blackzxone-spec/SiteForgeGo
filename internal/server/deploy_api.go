package server

// deploy_api.go — HTTP-интеграция Шага 28 (28b): продакшн-сборка с Deploy
// Gate (internal/deploy builder) и SSH-деплой с откатом (ssh_deploy).
// Секреты (пути к SSH-ключам, токены) НЕ логируются и НЕ возвращаются в
// ответах; в тело запроса секреты не передаются — только пути к файлам ключей
// на машине сервера SiteForge.

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"

	"siteforge/internal/deploy"
	"siteforge/internal/storage"
)

// DeployAPI — эндпоинты деплоя проекта.
type DeployAPI struct {
	mgr *storage.Manager
}

// NewDeployAPI создаёт API деплоя для хранилища mgr.
func NewDeployAPI(mgr *storage.Manager) *DeployAPI {
	return &DeployAPI{mgr: mgr}
}

// Register монтирует эндпоинты деплоя на маршрутизатор (до APIServer.Start:
// маршруты /api/* наследуют X-SF-Token и Host/Origin).
func (a *DeployAPI) Register(mux *http.ServeMux) {
	base := "/api/projects/{project}"
	mux.HandleFunc("POST "+base+"/deploy/build", a.handleBuild)
	mux.HandleFunc("POST "+base+"/deploy/ssh", a.handleSSHDeploy)
	mux.HandleFunc("POST "+base+"/deploy/rollback", a.handleRollback)
}

// --- DTO -------------------------------------------------------------------

type deployBuildRequest struct {
	Domain     string             `json:"domain"`
	AllowDraft bool               `json:"allow_draft"`
	Gate       deploy.GateOptions `json:"gate"`
}

type deployBuildResponse struct {
	OutDir   string               `json:"out_dir"`
	Draft    bool                 `json:"draft"`
	ZipPath  string               `json:"zip_path"`
	Blockers []deploy.GateBlocker `json:"blockers"`
}

type deploySSHRequest struct {
	Domain         string `json:"domain"`
	Host           string `json:"host"`
	IdentityFile   string `json:"identity_file"`
	KnownHostsFile string `json:"known_hosts_file"`
	RemoteRoot     string `json:"remote_root"`
	FormdUpstream  string `json:"formd_upstream"`
	CertbotEmail   string `json:"certbot_email"`
}

type deploySSHResponse struct {
	ReleaseDir string `json:"release_dir"`
	PrevTarget string `json:"prev_target"`
	CertbotRan bool   `json:"certbot_ran"`
}

type deployRollbackRequest struct {
	Domain         string `json:"domain"`
	Host           string `json:"host"`
	IdentityFile   string `json:"identity_file"`
	KnownHostsFile string `json:"known_hosts_file"`
	RemoteRoot     string `json:"remote_root"`
}

type deployRollbackResponse struct {
	Target string `json:"target"`
}

// --- обработчики ------------------------------------------------------------

func (a *DeployAPI) requireProject(w http.ResponseWriter, project string) bool {
	if _, err := a.mgr.ReadMeta(project); err != nil {
		writeJSONError(w, http.StatusNotFound, "проект не найден")
		return false
	}
	return true
}

func (a *DeployAPI) handleBuild(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if !a.requireProject(w, project) {
		return
	}
	var req deployBuildRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "некорректное тело запроса")
		return
	}
	// P2-8: сборка и Deploy Gate рекурсивно читают working/; Undo/Redo
	// (restore) переименовывает каталог целиком — под RLock читатель не
	// получит ENOENT в окне переименования (BuildProduction не мутит проект).
	a.mgr.ReadLock(project)
	res, err := deploy.BuildProduction(a.mgr.ProjectDir(project), deploy.BuildOptions{
		Domain:     req.Domain,
		AllowDraft: req.AllowDraft,
		Gate:       req.Gate,
	})
	a.mgr.ReadUnlock(project)
	if err != nil {
		var blocked *deploy.GateBlockedError
		if errors.As(err, &blocked) {
			// Структурированный отчёт вместо склеенной строки всех причин (32b);
			// по умолчанию — агрегированная выгрузка по (category, file, reason)
			// (P1-1), полная — ?blockers=full.
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			payload := map[string]any{
				"error":  sanitizeUserMessage(blocked.Error()),
				"counts": blocked.Report.Counts,
			}
			if r.URL.Query().Get("blockers") == "full" {
				payload["blockers"] = blocked.Report.Blockers
				payload["truncated"] = false
			} else {
				groups, truncated := deploy.AggregateGateBlockers(blocked.Report.Blockers)
				payload["blockers"] = groups
				payload["truncated"] = truncated
			}
			_ = json.NewEncoder(w).Encode(payload)
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, deployBuildResponse{OutDir: res.OutDir, Draft: res.Draft, ZipPath: res.ZipPath, Blockers: res.Report.Blockers})
}

func (a *DeployAPI) handleSSHDeploy(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if !a.requireProject(w, project) {
		writeJSONError(w, http.StatusNotFound, "проект не найден")
		return
	}
	var req deploySSHRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "некорректное тело запроса")
		return
	}
	siteDir := filepath.Join(a.mgr.ProjectDir(project), storage.DirExports, "site")
	dep, err := deploy.NewDeployer(deploy.DeployOptions{
		Domain:         req.Domain,
		Host:           req.Host,
		IdentityFile:   req.IdentityFile,
		KnownHostsFile: req.KnownHostsFile,
		RemoteRoot:     req.RemoteRoot,
		FormdUpstream:  req.FormdUpstream,
		CertbotEmail:   req.CertbotEmail,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := dep.Deploy(r.Context(), siteDir)
	if err != nil {
		// Ошибки SSH/DNS не содержат секретов (пути и тексты nginx/certbot).
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, deploySSHResponse{ReleaseDir: res.ReleaseDir, PrevTarget: res.PrevTarget, CertbotRan: res.CertbotRan})
}

func (a *DeployAPI) handleRollback(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if !a.requireProject(w, project) {
		writeJSONError(w, http.StatusNotFound, "проект не найден")
		return
	}
	var req deployRollbackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "некорректное тело запроса")
		return
	}
	dep, err := deploy.NewDeployer(deploy.DeployOptions{
		Domain:         req.Domain,
		Host:           req.Host,
		IdentityFile:   req.IdentityFile,
		KnownHostsFile: req.KnownHostsFile,
		RemoteRoot:     req.RemoteRoot,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	target, err := dep.Rollback()
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, deployRollbackResponse{Target: target})
}
