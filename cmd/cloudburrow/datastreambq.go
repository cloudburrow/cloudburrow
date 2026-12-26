package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/bigquery"
	bqstorage "cloud.google.com/go/bigquery/storage/apiv1"
	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/datastream"
)

// dsBigQuery is datastream.BigQuery over the instance's BigQuery: its
// REST API for datasets and tables, and, as Google's Datastream writes,
// the Storage Write API's _default stream for rows, with the
// _CHANGE_TYPE and _CHANGE_SEQUENCE_NUMBER pseudo-columns in merge mode,
// which BigQuery applies by the table's primary key.
type dsBigQuery struct {
	rest, write func() *netfwd.Forwarder
	once        sync.Mutex
	client      *bqstorage.BigQueryWriteClient
	clientAddr  string
	seq         atomic.Int64
}

func (b *dsBigQuery) restClient(ctx context.Context, project string) (*bigquery.Client, error) {
	f := b.rest()
	if f == nil || f.HostAddr() == "" {
		return nil, errors.New("BigQuery has not started on this instance")
	}
	return bigquery.NewClient(ctx, project, option.WithEndpoint("http://"+f.HostAddr()), option.WithoutAuthentication(),
		option.WithHTTPClient(ownerHTTPWith(&http.Client{Timeout: 2 * time.Minute})))
}

func (b *dsBigQuery) writeClient(ctx context.Context) (*bqstorage.BigQueryWriteClient, error) {
	f := b.write()
	if f == nil || f.HostAddr() == "" {
		return nil, errors.New("the BigQuery Storage API has not started on this instance")
	}
	b.once.Lock()
	defer b.once.Unlock()
	if b.client != nil && b.clientAddr == f.HostAddr() {
		return b.client, nil
	}
	// Never Google's endpoint: the instance's, without credentials.
	c, err := bqstorage.NewBigQueryWriteClient(context.WithoutCancel(ctx), option.WithEndpoint(f.HostAddr()), option.WithoutAuthentication(), ownerGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		return nil, err
	}
	if b.client != nil {
		_ = b.client.Close()
	}
	b.client, b.clientAddr = c, f.HostAddr()
	return c, nil
}

func notFound(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusNotFound
}

func (b *dsBigQuery) EnsureDataset(ctx context.Context, project, dataset, location, kmsKey string) error {
	c, err := b.restClient(ctx, project)
	if err != nil {
		return err
	}
	defer c.Close()
	ds := c.Dataset(dataset)
	if _, err := ds.Metadata(ctx); err == nil {
		return nil
	} else if !notFound(err) {
		return err
	}
	md := &bigquery.DatasetMetadata{Location: location}
	if kmsKey != "" {
		md.DefaultEncryptionConfig = &bigquery.EncryptionConfig{KMSKeyName: kmsKey}
	}
	if err := ds.Create(ctx, md); err != nil {
		var ge *googleapi.Error
		if errors.As(err, &ge) && ge.Code == http.StatusConflict {
			return nil
		}
		return err
	}
	return nil
}

func dsSchema(fields []datastream.BQField) bigquery.Schema {
	var out bigquery.Schema
	for _, f := range fields {
		fs := &bigquery.FieldSchema{Name: f.Name, Repeated: f.Repeated}
		switch f.Type {
		case "INT64":
			fs.Type = bigquery.IntegerFieldType
		case "FLOAT64":
			fs.Type = bigquery.FloatFieldType
		case "BOOL":
			fs.Type = bigquery.BooleanFieldType
		case "RECORD":
			fs.Type = bigquery.RecordFieldType
			fs.Schema = dsSchema(f.Fields)
		default:
			fs.Type = bigquery.FieldType(f.Type)
		}
		out = append(out, fs)
	}
	return out
}

// EnsureTable makes the table, with its primary key; an existing table
// gets the columns it lacks (a source's added columns).
func (b *dsBigQuery) EnsureTable(ctx context.Context, project, dataset, table string, schema []datastream.BQField, primaryKeys []string) error {
	c, err := b.restClient(ctx, project)
	if err != nil {
		return err
	}
	defer c.Close()
	t := c.Dataset(dataset).Table(table)
	md, err := t.Metadata(ctx)
	if notFound(err) {
		tm := &bigquery.TableMetadata{Schema: dsSchema(schema)}
		if len(primaryKeys) > 0 {
			tm.TableConstraints = &bigquery.TableConstraints{PrimaryKey: &bigquery.PrimaryKey{Columns: primaryKeys}}
		}
		if err := t.Create(ctx, tm); err != nil {
			var ge *googleapi.Error
			if errors.As(err, &ge) && ge.Code == http.StatusConflict {
				return nil
			}
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, f := range md.Schema {
		have[strings.ToLower(f.Name)] = true
	}
	next := append(bigquery.Schema{}, md.Schema...)
	added := false
	for _, f := range dsSchema(schema) {
		if !have[strings.ToLower(f.Name)] {
			next = append(next, f)
			added = true
		}
	}
	if !added {
		return nil
	}
	_, err = t.Update(ctx, bigquery.TableMetadataToUpdate{Schema: next}, md.ETag)
	return err
}

// Apply writes rows: in merge mode each an UPSERT, or a DELETE when its
// _deleted is set, ordered by its source timestamp and then the order
// written.
func (b *dsBigQuery) Apply(ctx context.Context, project, dataset, table string, schema []datastream.BQField, primaryKeys []string,
	merge bool, rows []map[string]any) error {
	if len(rows) == 0 {
		return nil
	}
	dp, md, err := dsDescriptor(schema, merge)
	if err != nil {
		return err
	}
	var serialized [][]byte
	for _, r := range rows {
		m := dynamicpb.NewMessage(md)
		if err := dsFill(m, schema, r); err != nil {
			return err
		}
		if merge {
			typ := "UPSERT"
			if d, _ := r["_deleted"].(bool); d {
				typ = "DELETE"
			}
			m.Set(md.Fields().ByName("_CHANGE_TYPE"), protoreflect.ValueOfString(typ))
			var st int64
			if meta, ok := r["datastream_metadata"].(map[string]any); ok {
				st, _ = meta["source_timestamp"].(int64)
			}
			m.Set(md.Fields().ByName("_CHANGE_SEQUENCE_NUMBER"), protoreflect.ValueOfString(fmt.Sprintf("%X/%X", st, b.seq.Add(1))))
		}
		out, err := proto.Marshal(m)
		if err != nil {
			return err
		}
		serialized = append(serialized, out)
	}
	client, err := b.writeClient(ctx)
	if err != nil {
		return err
	}
	name := "projects/" + project + "/datasets/" + dataset + "/tables/" + table + "/streams/_default"
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	stream, err := client.AppendRows(ctx)
	if err != nil {
		return err
	}
	for start := 0; start < len(serialized); start += 500 {
		end := min(start+500, len(serialized))
		if err := stream.Send(&storagepb.AppendRowsRequest{WriteStream: name,
			Rows: &storagepb.AppendRowsRequest_ProtoRows{ProtoRows: &storagepb.AppendRowsRequest_ProtoData{
				WriterSchema: &storagepb.ProtoSchema{ProtoDescriptor: dp},
				Rows:         &storagepb.ProtoRows{SerializedRows: serialized[start:end]}}}}); err != nil {
			return err
		}
		resp, err := stream.Recv()
		if err != nil {
			return err
		}
		if st := resp.GetError(); st != nil {
			msg := st.GetMessage()
			for _, re := range resp.GetRowErrors() {
				msg += "; row " + strconv.Itoa(start+int(re.GetIndex())) + ": " + re.GetMessage()
			}
			return errors.New(msg)
		}
	}
	return stream.CloseSend()
}

var dsProtoName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func dsDescriptor(schema []datastream.BQField, merge bool) (*descriptorpb.DescriptorProto, protoreflect.MessageDescriptor, error) {
	dp := dsMessage("ds_row", ".ds_row", schema)
	if merge {
		n := int32(len(dp.Field))
		for i, name := range []string{"_CHANGE_TYPE", "_CHANGE_SEQUENCE_NUMBER"} {
			dp.Field = append(dp.Field, &descriptorpb.FieldDescriptorProto{Name: proto.String(name), Number: proto.Int32(n + int32(i) + 1),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()})
		}
	}
	fd, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{Name: proto.String("ds_row.proto"), Syntax: proto.String("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{dp}}, nil)
	if err != nil {
		return nil, nil, err
	}
	return dp, fd.Messages().ByName("ds_row"), nil
}

func dsMessage(name, full string, fields []datastream.BQField) *descriptorpb.DescriptorProto {
	dp := &descriptorpb.DescriptorProto{Name: proto.String(name)}
	for i, c := range fields {
		f := &descriptorpb.FieldDescriptorProto{Name: proto.String(c.Name), Number: proto.Int32(int32(i) + 1),
			Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		if !dsProtoName.MatchString(c.Name) {
			f.Name = proto.String(fmt.Sprintf("col_%d", i+1))
			opts := &descriptorpb.FieldOptions{}
			proto.SetExtension(opts, storagepb.E_ColumnName, c.Name)
			f.Options = opts
		}
		if c.Repeated {
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}
		switch c.Type {
		case "INT64", "TIMESTAMP":
			f.Type = descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum()
		case "FLOAT64":
			f.Type = descriptorpb.FieldDescriptorProto_TYPE_DOUBLE.Enum()
		case "BOOL":
			f.Type = descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum()
		case "BYTES":
			f.Type = descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum()
		case "RECORD":
			sub := fmt.Sprintf("R%d", i+1)
			dp.NestedType = append(dp.NestedType, dsMessage(sub, full+"."+sub, c.Fields))
			f.Type = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
			f.TypeName = proto.String(full + "." + sub)
		default:
			f.Type = descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()
		}
		dp.Field = append(dp.Field, f)
	}
	return dp
}

func dsFill(m protoreflect.Message, fields []datastream.BQField, row map[string]any) error {
	fds := m.Descriptor().Fields()
	for i, c := range fields {
		v, ok := row[c.Name]
		if !ok || v == nil {
			continue
		}
		fd := fds.ByNumber(protoreflect.FieldNumber(i + 1))
		if fd.IsList() {
			l := m.Mutable(fd).List()
			switch items := v.(type) {
			case []string:
				for _, x := range items {
					l.Append(protoreflect.ValueOfString(x))
				}
			case []any:
				for _, x := range items {
					pv, err := dsValue(m, fd, c, x)
					if err != nil {
						return err
					}
					l.Append(pv)
				}
			}
			continue
		}
		pv, err := dsValue(m, fd, c, v)
		if err != nil {
			return err
		}
		m.Set(fd, pv)
	}
	return nil
}

func dsText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case json.Number:
		return x.String()
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

// dsValue is a row value (datastream's bqRow) as fd's value.
func dsValue(m protoreflect.Message, fd protoreflect.FieldDescriptor, c datastream.BQField, v any) (protoreflect.Value, error) {
	switch c.Type {
	case "RECORD":
		sub, ok := v.(map[string]any)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("field %s is not a record", c.Name)
		}
		nm := m.NewField(fd).Message()
		if err := dsFill(nm, c.Fields, sub); err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfMessage(nm), nil
	case "INT64":
		switch x := v.(type) {
		case int64:
			return protoreflect.ValueOfInt64(x), nil
		case int:
			return protoreflect.ValueOfInt64(int64(x)), nil
		case bool:
			if x {
				return protoreflect.ValueOfInt64(1), nil
			}
			return protoreflect.ValueOfInt64(0), nil
		}
		n, err := strconv.ParseInt(dsText(v), 10, 64)
		if err != nil {
			return protoreflect.Value{}, fmt.Errorf("field %s: %v is not an integer", c.Name, v)
		}
		return protoreflect.ValueOfInt64(n), nil
	case "FLOAT64":
		if f, ok := v.(float64); ok {
			return protoreflect.ValueOfFloat64(f), nil
		}
		f, err := strconv.ParseFloat(dsText(v), 64)
		if err != nil {
			return protoreflect.Value{}, fmt.Errorf("field %s: %v is not a number", c.Name, v)
		}
		return protoreflect.ValueOfFloat64(f), nil
	case "BOOL":
		if b, ok := v.(bool); ok {
			return protoreflect.ValueOfBool(b), nil
		}
		s := strings.ToLower(dsText(v))
		return protoreflect.ValueOfBool(s == "t" || s == "true" || s == "1"), nil
	case "BYTES":
		if b, ok := v.([]byte); ok {
			return protoreflect.ValueOfBytes(b), nil
		}
		b, err := base64.StdEncoding.DecodeString(dsText(v))
		if err != nil {
			return protoreflect.ValueOfBytes([]byte(dsText(v))), nil
		}
		return protoreflect.ValueOfBytes(b), nil
	case "TIMESTAMP":
		if t, ok := v.(time.Time); ok {
			return protoreflect.ValueOfInt64(t.UnixMicro()), nil
		}
		s := dsText(v)
		for _, l := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
			if t, err := time.Parse(l, s); err == nil {
				return protoreflect.ValueOfInt64(t.UnixMicro()), nil
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return protoreflect.ValueOfInt64(int64(math.Round(f * 1e6))), nil
		}
		return protoreflect.Value{}, fmt.Errorf("field %s: %q is not a TIMESTAMP", c.Name, s)
	case "DATE":
		if t, ok := v.(time.Time); ok {
			return protoreflect.ValueOfString(t.Format("2006-01-02")), nil
		}
	case "DATETIME":
		if t, ok := v.(time.Time); ok {
			return protoreflect.ValueOfString(t.Format("2006-01-02 15:04:05.999999")), nil
		}
	case "TIME":
		if t, ok := v.(time.Time); ok {
			return protoreflect.ValueOfString(t.Format("15:04:05.999999")), nil
		}
	case "JSON":
		switch v.(type) {
		case string, []byte:
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return protoreflect.Value{}, err
			}
			return protoreflect.ValueOfString(string(b)), nil
		}
	}
	return protoreflect.ValueOfString(dsText(v)), nil
}
