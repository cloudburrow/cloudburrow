package main

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/dataplex"
)

// dataplexWarehouse runs Dataplex's data scans (#3064) on the instance's
// BigQuery with the official client, as the BigQuery Data Transfer
// Service's runs do: the table's schema, the rules' and profiles'
// queries, and the results tables' creation and rows.
type dataplexWarehouse struct{ tunnel func() *netfwd.Forwarder }

func (w dataplexWarehouse) client(ctx context.Context, project string) (*bigquery.Client, error) {
	f := w.tunnel()
	if f == nil || f.HostAddr() == "" {
		return nil, status.Error(codes.FailedPrecondition, "BigQuery has not started on this instance")
	}
	return bigquery.NewClient(ctx, project, option.WithEndpoint("http://"+f.HostAddr()), option.WithoutAuthentication())
}

// dpError keeps BigQuery's HTTP status as a gRPC code.
func dpError(err error) error {
	var g *googleapi.Error
	if errors.As(err, &g) {
		switch g.Code {
		case http.StatusNotFound:
			return status.Error(codes.NotFound, g.Message)
		case http.StatusBadRequest:
			return status.Error(codes.InvalidArgument, g.Message)
		case http.StatusConflict:
			return status.Error(codes.AlreadyExists, g.Message)
		}
		return status.Error(codes.Unknown, g.Message)
	}
	return err
}

func dpColumns(s bigquery.Schema) []dataplex.Column {
	out := make([]dataplex.Column, 0, len(s))
	for _, f := range s {
		mode := "NULLABLE"
		switch {
		case f.Repeated:
			mode = "REPEATED"
		case f.Required:
			mode = "REQUIRED"
		}
		out = append(out, dataplex.Column{Name: f.Name, Type: string(f.Type), Mode: mode, Fields: dpColumns(f.Schema)})
	}
	return out
}

func dpSchema(cols []dataplex.Column) bigquery.Schema {
	out := make(bigquery.Schema, 0, len(cols))
	for _, c := range cols {
		out = append(out, &bigquery.FieldSchema{Name: c.Name, Type: bigquery.FieldType(c.Type), Repeated: c.Mode == "REPEATED",
			Required: c.Mode == "REQUIRED", Schema: dpSchema(c.Fields)})
	}
	return out
}

func (w dataplexWarehouse) Table(ctx context.Context, project, dataset, table string) (*dataplex.Table, error) {
	c, err := w.client(ctx, project)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	md, err := c.DatasetInProject(project, dataset).Table(table).Metadata(ctx)
	if err != nil {
		return nil, dpError(err)
	}
	kind := string(md.Type)
	if kind == "" {
		kind = "TABLE"
	}
	return &dataplex.Table{Kind: kind, Location: md.Location, Columns: dpColumns(md.Schema)}, nil
}

// dpValue is a result's value as the dataplex package reads it.
func dpValue(v bigquery.Value) any {
	switch x := v.(type) {
	case nil, bool, int64, float64, string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case civil.Date:
		return x.String()
	case civil.Time:
		return x.String()
	case civil.DateTime:
		return x.String()
	case *big.Rat:
		return x.FloatString(9)
	case []bigquery.Value:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = dpValue(e)
		}
		return out
	}
	return v
}

func (w dataplexWarehouse) Query(ctx context.Context, project, sql string) (*dataplex.Rows, error) {
	c, err := w.client(ctx, project)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	it, err := c.Query(sql).Read(ctx)
	if err != nil {
		return nil, dpError(err)
	}
	rows := &dataplex.Rows{}
	for {
		var vals []bigquery.Value
		err := it.Next(&vals)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, dpError(err)
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = dpValue(v)
		}
		rows.Values = append(rows.Values, row)
	}
	rows.Columns = dpColumns(it.Schema)
	return rows, nil
}

func (w dataplexWarehouse) EnsureTable(ctx context.Context, project, dataset, table string, schema []dataplex.Column, partitionField string) error {
	c, err := w.client(ctx, project)
	if err != nil {
		return err
	}
	defer c.Close()
	t := c.DatasetInProject(project, dataset).Table(table)
	if _, err := t.Metadata(ctx); err == nil {
		return nil
	}
	md := &bigquery.TableMetadata{Schema: dpSchema(schema)}
	if partitionField != "" {
		md.TimePartitioning = &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType, Field: partitionField}
	}
	if err := t.Create(ctx, md); err != nil {
		var g *googleapi.Error
		if errors.As(err, &g) && g.Code == http.StatusConflict {
			return nil
		}
		return dpError(err)
	}
	return nil
}

// dpRow is a row to insert.
type dpRow map[string]any

func (r dpRow) Save() (map[string]bigquery.Value, string, error) {
	out := make(map[string]bigquery.Value, len(r))
	for k, v := range r {
		out[k] = v
	}
	return out, "", nil
}

func (w dataplexWarehouse) Insert(ctx context.Context, project, dataset, table string, rows []map[string]any) error {
	c, err := w.client(ctx, project)
	if err != nil {
		return err
	}
	defer c.Close()
	savers := make([]bigquery.ValueSaver, len(rows))
	for i, r := range rows {
		savers[i] = dpRow(r)
	}
	if err := c.DatasetInProject(project, dataset).Table(table).Inserter().Put(ctx, savers); err != nil {
		return dpError(err)
	}
	return nil
}

// Tables lists the project's tables (at most 500), for the console's
// Create data scan forms.
func (w dataplexWarehouse) Tables(ctx context.Context, project string) ([]string, error) {
	c, err := w.client(ctx, project)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var out []string
	dit := c.Datasets(ctx)
	for len(out) < 500 {
		ds, err := dit.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return out, dpError(err)
		}
		tit := ds.Tables(ctx)
		for len(out) < 500 {
			t, err := tit.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				return out, dpError(err)
			}
			out = append(out, project+"."+ds.DatasetID+"."+t.TableID)
		}
	}
	return out, nil
}
