package cdn

import (
	"net/http"
	"strconv"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
)

// Path is the prefix of the purge routes.
const Path = "/v1/cdn/"

// Register mounts the purge routes: DELETE Path purges the tenant,
// Path+"{bucket}" a bucket and Path+"{bucket}/{key...}" an object;
// ?transformations=true purges the image transformations instead. p may
// be nil when no endpoint is configured.
func Register(mux *http.ServeMux, env *api.Env, p *Purger) {
	h := &handler{env: env, p: p}
	mux.HandleFunc("DELETE "+Path+"{$}", func(w http.ResponseWriter, r *http.Request) {
		h.serve(w, r, core.OpCDNPurgeTenant, "", "")
	})
	mux.HandleFunc("DELETE "+Path+"{bucket}", func(w http.ResponseWriter, r *http.Request) {
		h.serve(w, r, core.OpCDNPurgeBucket, r.PathValue("bucket"), "")
	})
	mux.HandleFunc("DELETE "+Path+"{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		h.serve(w, r, core.OpCDNPurgeObject, r.PathValue("bucket"), r.PathValue("key"))
	})
}

type handler struct {
	env *api.Env
	p   *Purger
}

type success struct {
	Message string `json:"message"`
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, op core.Operation, bucket, key string) {
	req := api.FromContext(r.Context())
	if err := h.purge(req, r, op, bucket, key); err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, success{Message: "success"})
}

func (h *handler) purge(req *api.Request, r *http.Request, op core.Operation, bucket, key string) error {
	if !req.Tenant.Features.PurgeCache {
		return &core.Error{Code: core.CodeFeatureNotEnabled, Status: http.StatusForbidden, Message: "feature not enabled for this tenant"}
	}
	p, err := req.Principal()
	if err != nil {
		return err
	}
	if p.Role != core.RoleService {
		return core.AccessDenied("Access denied: purging the cache requires the service role")
	}
	if op == core.OpCDNPurgeObject && key == "" {
		return core.InvalidRequest("The object name is required")
	}
	var transforms bool
	if v := r.URL.Query().Get("transformations"); v != "" {
		if transforms, err = strconv.ParseBool(v); err != nil {
			return core.InvalidRequest("transformations must be a boolean")
		}
	}
	if h.p == nil {
		return core.MissingParameter("cdn_purge_url")
	}
	purge := h.p.Purge
	if transforms {
		purge = h.p.PurgeTransforms
	}
	if err := purge(r.Context(), req.Tenant.ID, bucket, key); err != nil {
		return &core.Error{Code: core.CodeInternalError, Status: http.StatusInternalServerError, Message: "Error purging cache", Err: err}
	}
	return nil
}
