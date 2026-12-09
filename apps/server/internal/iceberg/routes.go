package iceberg

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

func createBucket(c *call) error {
	var in struct {
		Name *string `json:"name"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	if in.Name == nil {
		return core.InvalidRequest("body must have required property 'name'")
	}
	b, err := c.svc.CreateBucket(c.r.Context(), *in.Name)
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	}{b.Name, b.Name, isoTime(b.CreatedAt), isoTime(b.UpdatedAt)})
	return nil
}

type bucketJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Format    string `json:"format"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func listBuckets(c *call) error {
	limit, err := c.intQuery("limit", 1)
	if err != nil {
		return err
	}
	offset, err := c.intQuery("offset", 0)
	if err != nil {
		return err
	}
	col, err := c.enumQuery("sortColumn", "id", "name", "created_at", "updated_at")
	if err != nil {
		return err
	}
	order, err := c.enumQuery("sortOrder", "asc", "desc")
	if err != nil {
		return err
	}
	bs, err := c.svc.ListBuckets(c.r.Context(), core.AnalyticsListOptions{
		Limit: limit, Offset: offset, SortColumn: col, Descending: order == "desc", Search: c.r.URL.Query().Get("search"),
	})
	if err != nil {
		return err
	}
	out := make([]bucketJSON, len(bs))
	for i, b := range bs {
		out[i] = bucketJSON{
			ID: b.Name, Name: b.Name, Type: "ANALYTICS", Format: b.Format,
			CreatedAt: isoTime(b.CreatedAt), UpdatedAt: isoTime(b.UpdatedAt),
		}
	}
	writeJSON(c.w, http.StatusOK, out)
	return nil
}

func deleteBucket(c *call) error {
	if err := c.svc.DeleteBucket(c.r.Context(), c.r.PathValue("name")); err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, map[string]string{"message": "Successfully deleted"})
	return nil
}

func getConfig(c *call) error {
	warehouse := c.r.URL.Query().Get("warehouse")
	if !c.r.URL.Query().Has("warehouse") {
		return core.InvalidRequest("querystring must have required property 'warehouse'")
	}
	b, err := c.svc.Catalog(c.r.Context(), warehouse)
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, map[string]any{
		"defaults": map[string]string{
			"write.object-storage.partitioned-paths": "false",
			"s3.delete-enabled":                      "false",
			"io-impl":                                "org.apache.iceberg.aws.s3.S3FileIO",
			"write.object-storage.enabled":           "true",
			"prefix":                                 b.Name,
			"rest-metrics-reporting-enabled":         "false",
		},
		"overrides": map[string]string{"prefix": b.Name},
		"endpoints": Endpoints,
	})
	return nil
}

type namespaceJSON struct {
	Namespace  []string          `json:"namespace"`
	Properties map[string]string `json:"properties"`
}

func toNamespace(ns core.IcebergNamespace) namespaceJSON {
	p := ns.Properties
	if p == nil {
		p = map[string]string{}
	}
	return namespaceJSON{Namespace: []string{ns.Name}, Properties: p}
}

func createNamespace(c *call) error {
	var in struct {
		Namespace  *string           `json:"namespace"`
		Properties map[string]string `json:"properties"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	if in.Namespace == nil {
		return core.InvalidRequest("body must have required property 'namespace'")
	}
	ns, err := c.svc.CreateNamespace(c.r.Context(), c.r.PathValue("prefix"), *in.Namespace, in.Properties)
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, toNamespace(ns))
	return nil
}

// page writes a page and its next-page-token.
func page(c *call, key string, items any, next string) {
	out := map[string]any{key: items}
	if next != "" {
		out["next-page-token"] = next
	}
	writeJSON(c.w, http.StatusOK, out)
}

func listNamespaces(c *call) error {
	size, err := c.intQuery("pageSize", 0)
	if err != nil {
		return err
	}
	if size == 0 {
		size = 100
	}
	nss, next, err := c.svc.ListNamespaces(c.r.Context(), c.r.PathValue("prefix"), c.r.URL.Query().Get("pageToken"), size)
	if err != nil {
		return err
	}
	names := make([][]string, len(nss))
	for i, ns := range nss {
		names[i] = []string{ns.Name}
	}
	page(c, "namespaces", names, next)
	return nil
}

func loadNamespace(c *call) error {
	ns, err := c.svc.Namespace(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace"))
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, toNamespace(ns))
	return nil
}

func namespaceExists(c *call) error {
	if _, err := c.svc.Namespace(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace")); err != nil {
		return err
	}
	return noContent(c)
}

func dropNamespace(c *call) error {
	if err := c.svc.DropNamespace(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace")); err != nil {
		return err
	}
	return noContent(c)
}

func createTable(c *call) error {
	b, err := c.body()
	if err != nil {
		return err
	}
	req, err := storage.ParseCreateTable(b)
	if err != nil {
		return err
	}
	out, err := c.svc.CreateTable(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace"), req)
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, out)
	return nil
}

type identifier struct {
	Namespace []string `json:"namespace"`
	Name      string   `json:"name"`
}

func listTables(c *call) error {
	size, err := c.intQuery("pageSize", 0)
	if err != nil {
		return err
	}
	ns := c.r.PathValue("namespace")
	ts, next, err := c.svc.ListTables(c.r.Context(), c.r.PathValue("prefix"), ns, c.r.URL.Query().Get("pageToken"), size)
	if err != nil {
		return err
	}
	ids := make([]identifier, len(ts))
	for i, t := range ts {
		ids[i] = identifier{Namespace: []string{ns}, Name: t.Name}
	}
	page(c, "identifiers", ids, next)
	return nil
}

func loadTable(c *call) error {
	out, err := c.svc.LoadTable(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace"), c.r.PathValue("table"), "")
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, out)
	return nil
}

func tableExists(c *call) error {
	if err := c.svc.TableExists(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace"), c.r.PathValue("table")); err != nil {
		return err
	}
	return noContent(c)
}

func updateTable(c *call) error {
	b, err := c.body()
	if err != nil {
		return err
	}
	var in map[string]json.RawMessage
	if err := json.Unmarshal(b, &in); err != nil || in == nil {
		return core.InvalidRequest("body must be object")
	}
	for _, k := range []string{"requirements", "updates"} {
		v, ok := in[k]
		if !ok {
			return core.InvalidRequest("body must have required property '" + k + "'")
		}
		if t := strings.TrimSpace(string(v)); !strings.HasPrefix(t, "[") {
			return core.InvalidRequest("body/" + k + " must be array")
		}
	}
	out, err := c.svc.UpdateTable(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace"), c.r.PathValue("table"), b)
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, out)
	return nil
}

func dropTable(c *call) error {
	purge, err := c.enumQuery("purgeRequested", "true", "false", "True", "False")
	if err != nil {
		return err
	}
	if err := c.svc.DropTable(c.r.Context(), c.r.PathValue("prefix"), c.r.PathValue("namespace"), c.r.PathValue("table"),
		strings.EqualFold(purge, "true")); err != nil {
		return err
	}
	return noContent(c)
}
