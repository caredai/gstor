package vectors

import (
	"encoding/json"
	"strconv"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

type bucketRef struct {
	VectorBucketName string `json:"vectorBucketName"`
}

type indexRef struct {
	VectorBucketName string `json:"vectorBucketName"`
	IndexName        string `json:"indexName"`
}

type listOptions struct {
	MaxResults int    `json:"maxResults"`
	NextToken  string `json:"nextToken"`
	Prefix     string `json:"prefix"`
}

func (o listOptions) core() (core.VectorListOptions, error) {
	if o.MaxResults < 0 || o.MaxResults > vector.MaxListBuckets {
		return core.VectorListOptions{}, core.InvalidRequest("body/maxResults must be <= 500")
	}
	return core.VectorListOptions{Prefix: o.Prefix, After: o.NextToken, Limit: o.MaxResults}, nil
}

type bucketJSON struct {
	VectorBucketName string `json:"vectorBucketName"`
	CreationTime     int64  `json:"creationTime"`
}

func toBucket(b core.VectorBucket) bucketJSON {
	return bucketJSON{VectorBucketName: b.Name, CreationTime: b.CreatedAt.Unix()}
}

func createBucket(c *call) (any, error) {
	var in bucketRef
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	return nil, c.svc.CreateBucket(c.r.Context(), in.VectorBucketName)
}

func getBucket(c *call) (any, error) {
	var in bucketRef
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	b, err := c.svc.GetBucket(c.r.Context(), in.VectorBucketName)
	if err != nil {
		return nil, err
	}
	return map[string]any{"vectorBucket": toBucket(b)}, nil
}

func listBuckets(c *call) (any, error) {
	var in listOptions
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	opts, err := in.core()
	if err != nil {
		return nil, err
	}
	bs, next, err := c.svc.ListBuckets(c.r.Context(), opts)
	if err != nil {
		return nil, err
	}
	out := struct {
		VectorBuckets []bucketJSON `json:"vectorBuckets"`
		NextToken     string       `json:"nextToken,omitempty"`
	}{VectorBuckets: make([]bucketJSON, len(bs)), NextToken: next}
	for i, b := range bs {
		out.VectorBuckets[i] = toBucket(b)
	}
	return out, nil
}

func deleteBucket(c *call) (any, error) {
	var in bucketRef
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	return nil, c.svc.DeleteBucket(c.r.Context(), in.VectorBucketName)
}

type metadataConfiguration struct {
	NonFilterableMetadataKeys []string `json:"nonFilterableMetadataKeys"`
}

func createIndex(c *call) (any, error) {
	var in struct {
		indexRef
		DataType              vector.DataType        `json:"dataType"`
		Dimension             int                    `json:"dimension"`
		DistanceMetric        vector.DistanceMetric  `json:"distanceMetric"`
		MetadataConfiguration *metadataConfiguration `json:"metadataConfiguration"`
	}
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	idx := core.VectorIndex{
		Bucket: in.VectorBucketName, Name: in.IndexName,
		Config: vector.IndexConfig{DataType: in.DataType, Dimension: in.Dimension, DistanceMetric: in.DistanceMetric},
	}
	if m := in.MetadataConfiguration; m != nil {
		if m.NonFilterableMetadataKeys == nil {
			return nil, core.MissingParameter("metadataConfiguration.nonFilterableMetadataKeys")
		}
		if len(m.NonFilterableMetadataKeys) == 0 {
			return nil, core.InvalidParameter("metadataConfiguration.nonFilterableMetadataKeys",
				"metadataConfiguration.nonFilterableMetadataKeys must contain at least 1 key")
		}
		idx.Config.NonFilterableKeys = m.NonFilterableMetadataKeys
	}
	return nil, c.svc.CreateIndex(c.r.Context(), idx)
}

func getIndex(c *call) (any, error) {
	var in indexRef
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	idx, err := c.svc.GetIndex(c.r.Context(), in.VectorBucketName, in.IndexName)
	if err != nil {
		return nil, err
	}
	out := struct {
		IndexName             string                 `json:"indexName"`
		DataType              vector.DataType        `json:"dataType"`
		Dimension             int                    `json:"dimension"`
		DistanceMetric        vector.DistanceMetric  `json:"distanceMetric"`
		MetadataConfiguration *metadataConfiguration `json:"metadataConfiguration"`
		VectorBucketName      string                 `json:"vectorBucketName"`
		CreationTime          int64                  `json:"creationTime"`
	}{
		IndexName: idx.Name, DataType: idx.Config.DataType, Dimension: idx.Config.Dimension,
		DistanceMetric: idx.Config.DistanceMetric, VectorBucketName: idx.Bucket, CreationTime: idx.CreatedAt.Unix(),
	}
	if len(idx.Config.NonFilterableKeys) > 0 {
		out.MetadataConfiguration = &metadataConfiguration{NonFilterableMetadataKeys: idx.Config.NonFilterableKeys}
	}
	return map[string]any{"index": out}, nil
}

func listIndexes(c *call) (any, error) {
	var in struct {
		bucketRef
		listOptions
	}
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	opts, err := in.core()
	if err != nil {
		return nil, err
	}
	idxs, next, err := c.svc.ListIndexes(c.r.Context(), in.VectorBucketName, opts)
	if err != nil {
		return nil, err
	}
	type indexJSON struct {
		IndexName        string `json:"indexName"`
		VectorBucketName string `json:"vectorBucketName"`
		CreationTime     int64  `json:"creationTime"`
	}
	out := struct {
		Indexes   []indexJSON `json:"indexes"`
		NextToken string      `json:"nextToken,omitempty"`
	}{Indexes: make([]indexJSON, len(idxs)), NextToken: next}
	for i, x := range idxs {
		out.Indexes[i] = indexJSON{IndexName: x.Name, VectorBucketName: x.Bucket, CreationTime: x.CreatedAt.Unix()}
	}
	return out, nil
}

func deleteIndex(c *call) (any, error) {
	var in indexRef
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	return nil, c.svc.DeleteIndex(c.r.Context(), in.VectorBucketName, in.IndexName)
}

type vectorData struct {
	Float32 []float32 `json:"float32"`
}

type vectorJSON struct {
	Key      string         `json:"key"`
	Data     *vectorData    `json:"data,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

func toVectors(vs []vector.Vector) []vectorJSON {
	out := make([]vectorJSON, len(vs))
	for i, v := range vs {
		out[i] = vectorJSON{Key: v.Key, Metadata: v.Metadata}
		if v.Data != nil {
			out[i].Data = &vectorData{Float32: v.Data}
		}
	}
	return out
}

func putVectors(c *call) (any, error) {
	var in struct {
		indexRef
		Vectors []struct {
			Key      *string        `json:"key"`
			Data     *vectorData    `json:"data"`
			Metadata map[string]any `json:"metadata"`
		} `json:"vectors"`
	}
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	vs := make([]vector.Vector, len(in.Vectors))
	for i, v := range in.Vectors {
		if v.Key == nil {
			return nil, core.MissingParameter("vectors.key")
		}
		if v.Data == nil || len(v.Data.Float32) == 0 {
			return nil, core.InvalidRequest("body/vectors/" + strconv.Itoa(i) + "/data/float32 must NOT have fewer than 1 items")
		}
		vs[i] = vector.Vector{Key: *v.Key, Data: v.Data.Float32, Metadata: v.Metadata}
	}
	return nil, c.svc.PutVectors(c.r.Context(), in.VectorBucketName, in.IndexName, vs)
}

func getVectors(c *call) (any, error) {
	var in struct {
		indexRef
		Keys           []string `json:"keys"`
		ReturnData     bool     `json:"returnData"`
		ReturnMetadata bool     `json:"returnMetadata"`
	}
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	vs, err := c.svc.GetVectors(c.r.Context(), in.VectorBucketName, in.IndexName, in.Keys, in.ReturnData, in.ReturnMetadata)
	if err != nil {
		return nil, err
	}
	return map[string]any{"vectors": toVectors(vs)}, nil
}

func listVectors(c *call) (any, error) {
	var in struct {
		indexRef
		MaxResults     int    `json:"maxResults"`
		NextToken      string `json:"nextToken"`
		ReturnData     bool   `json:"returnData"`
		ReturnMetadata bool   `json:"returnMetadata"`
		SegmentCount   *int   `json:"segmentCount"`
		SegmentIndex   *int   `json:"segmentIndex"`
	}
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	if in.MaxResults < 0 {
		return nil, core.InvalidRequest("body/maxResults must be >= 1")
	}
	page, err := c.svc.ListVectors(c.r.Context(), in.VectorBucketName, in.IndexName, core.VectorListQuery{
		Limit: in.MaxResults, After: in.NextToken, SegmentCount: in.SegmentCount, SegmentIndex: in.SegmentIndex,
		ReturnData: in.ReturnData, ReturnMetadata: in.ReturnMetadata,
	})
	if err != nil {
		return nil, err
	}
	return struct {
		Vectors   []vectorJSON `json:"vectors"`
		NextToken string       `json:"nextToken,omitempty"`
	}{toVectors(page.Vectors), page.NextToken}, nil
}

func queryVectors(c *call) (any, error) {
	var in struct {
		indexRef
		IndexArn       string          `json:"indexArn"`
		TopK           *int            `json:"topK"`
		QueryVector    *vectorData     `json:"queryVector"`
		Filter         json.RawMessage `json:"filter"`
		NextToken      string          `json:"nextToken"`
		ReturnDistance bool            `json:"returnDistance"`
		ReturnMetadata bool            `json:"returnMetadata"`
	}
	if err := c.decode(&in, true); err != nil {
		return nil, err
	}
	if in.TopK == nil {
		return nil, core.MissingParameter("topK")
	}
	if in.QueryVector == nil {
		return nil, core.MissingParameter("queryVector")
	}
	q := core.VectorQuery{
		Vector: in.QueryVector.Float32, TopK: *in.TopK, NextToken: in.NextToken,
		ReturnDistance: in.ReturnDistance, ReturnMetadata: in.ReturnMetadata,
	}
	if len(in.Filter) > 0 && string(in.Filter) != "null" {
		q.RawFilter = in.Filter
	}
	res, err := c.svc.QueryVectors(c.r.Context(), in.VectorBucketName, in.IndexName, q)
	if err != nil {
		return nil, err
	}
	type match struct {
		Key      string         `json:"key"`
		Distance json.Number    `json:"distance,omitempty"`
		Metadata map[string]any `json:"metadata,omitempty"`
	}
	out := struct {
		Vectors        []match               `json:"vectors"`
		DistanceMetric vector.DistanceMetric `json:"distanceMetric"`
		NextToken      string                `json:"nextToken,omitempty"`
	}{Vectors: make([]match, len(res.Vectors)), DistanceMetric: res.DistanceMetric, NextToken: res.NextToken}
	for i, m := range res.Vectors {
		out.Vectors[i] = match{Key: m.Key, Distance: m.Distance, Metadata: m.Metadata}
	}
	return out, nil
}

func deleteVectors(c *call) (any, error) {
	var in struct {
		indexRef
		Keys []string `json:"keys"`
	}
	if err := c.decode(&in, false); err != nil {
		return nil, err
	}
	return nil, c.svc.DeleteVectors(c.r.Context(), in.VectorBucketName, in.IndexName, in.Keys)
}
