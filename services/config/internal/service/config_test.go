package service

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	v1 "github.com/lens077/control-tower/api/config/v1"
	"github.com/lens077/control-tower/api/config/v1/configv1connect"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/presence"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"time"
)

// 历史版本存的是写入当时的明文。GetKey 把密钥打成 ****** 而 ListRevisions/GetRevision
// 原样吐出真值的话,脱敏就等于没做 —— 历史页面正是把 revision.value 直接渲染出来的地方。
func TestToPBRevision_MasksSecret(t *testing.T) {
	now := time.Now()
	rev := &biz.ConfigRevision{
		ID:        7,
		EntryID:   3,
		Version:   5,
		Format:    biz.FormatYAML,
		Value:     "password: hunter2",
		IsSecret:  true,
		Comment:   "改密码",
		Author:    "admin_01",
		CreatedAt: now,
	}

	pb := toPBRevision(rev)

	assert.Equal(t, maskedValue, pb.Value, "密钥的历史值必须脱敏")
	// 元数据照常返回:看得到「谁在什么时候改了」,只是看不到改成了什么
	assert.Equal(t, int32(5), pb.Version)
	assert.Equal(t, "admin_01", pb.Author)
	assert.Equal(t, "改密码", pb.Comment)
	require.NotNil(t, pb.CreatedAt)
	assert.Equal(t, now.Unix(), pb.CreatedAt.Seconds)
}

func TestWatchTargetsDeduplicatesKeys(t *testing.T) {
	targets := watchTargets("gateway", "pre", []string{"routes.yaml", "routes.yaml", "policies/model.conf"})
	if len(targets) != 2 {
		t.Fatalf("targets = %#v, want two unique keys", targets)
	}
	if targets[0].Key != "routes.yaml" || targets[1].Key != "policies/model.conf" {
		t.Fatalf("targets = %#v, want first-occurrence order", targets)
	}
}

func TestListClientConnections_MapsPresenceWithoutSecrets(t *testing.T) {
	registry := presence.NewRegistry()
	identity := presence.Identity{Name: "cart-service", Instance: "cart-1", Version: "dev"}
	target := presence.Target{Namespace: "cart", Environment: "dev", Key: "bootstrap.yaml"}
	registry.RecordRead(identity, target)
	registry.StartWatch(identity, []presence.Target{target})

	service := &ConfigService{presence: registry}
	// v2 的响应头经 CallInfo 写出:改走内存传输,客户端从 info 里断言。
	server := connect.NewServer()
	configv1connect.RegisterConfigServiceHandler(server, service)
	client := configv1connect.NewConfigServiceClient(connect.NewClient(connectinprocess.New(server)))
	ctx, info := connect.NewClientContext(t.Context())
	response, err := client.ListClientConnections(ctx, &v1.ListClientConnectionsRequest{})
	require.NoError(t, err)
	require.Len(t, response.Connections, 1)
	connection := response.Connections[0]
	assert.Equal(t, "cart-service", connection.ClientName)
	assert.Equal(t, "cart-1", connection.ClientInstance)
	assert.True(t, connection.Watching)
	require.Len(t, connection.Targets, 1)
	assert.Equal(t, "bootstrap.yaml", connection.Targets[0].Key)
	assert.Equal(t, string(presence.ModeLocal), info.ResponseHeader().Get(presence.ModeHeader))
}

func TestToPBRevision_KeepsPlainValue(t *testing.T) {
	pb := toPBRevision(&biz.ConfigRevision{
		Version:  2,
		Format:   biz.FormatYAML,
		Value:    "server:\n  addr: \"0.0.0.0:30006\"\n",
		IsSecret: false,
	})
	assert.Equal(t, "server:\n  addr: \"0.0.0.0:30006\"\n", pb.Value)
}

// toPBEntry 与 toPBRevision 必须用同一个占位值,否则前端要认两种「已脱敏」的写法。
func TestMaskedValue_SharedByEntryAndRevision(t *testing.T) {
	entry := toPBEntry(&biz.ConfigEntry{Value: "s3cret", IsSecret: true}, false)
	revision := toPBRevision(&biz.ConfigRevision{Value: "s3cret", IsSecret: true})
	assert.Equal(t, entry.Value, revision.Value)
	assert.Equal(t, maskedValue, entry.Value)
}

func TestToErr_MapsSchemaViolationToInvalidArgument(t *testing.T) {
	service := &ConfigService{}
	err := service.toErr(fmt.Errorf("%w: schema: invalid configuration at /search", biz.ErrInvalidFormat))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

type putTrackingRepo struct {
	putCount  int
	unchanged bool
}

func (*putTrackingRepo) ListNamespaces(context.Context) ([]*biz.NamespaceInfo, error) {
	return nil, nil
}

func (*putTrackingRepo) ListEntries(context.Context, string, string, string) ([]*biz.ConfigEntry, error) {
	return nil, nil
}

func (*putTrackingRepo) GetEntry(context.Context, string, string, string) (*biz.ConfigEntry, error) {
	return nil, biz.ErrKeyNotFound
}

func (r *putTrackingRepo) PutEntry(_ context.Context, in biz.PutParams) (*biz.ConfigEntry, bool, error) {
	r.putCount++
	return &biz.ConfigEntry{
		Namespace: in.Namespace, Environment: in.Environment, Key: in.Key,
		Format: in.Format, Value: in.Value, IsSecret: in.IsSecret,
	}, r.unchanged, nil
}

func (*putTrackingRepo) DeleteEntry(context.Context, biz.DeleteParams) (*biz.DeletedEntry, error) {
	panic("unexpected delete")
}
func (*putTrackingRepo) ListDeletedEntries(context.Context) ([]*biz.DeletedEntry, error) {
	panic("unexpected list")
}
func (*putTrackingRepo) RestoreDeletedEntry(context.Context, biz.RecycleTarget, func(*biz.ConfigEntry) error) (*biz.ConfigEntry, error) {
	panic("unexpected restore")
}
func (*putTrackingRepo) PurgeDeletedEntry(context.Context, biz.RecycleTarget) error {
	panic("unexpected purge")
}

func (*putTrackingRepo) ListRevisions(context.Context, string, string, string) ([]*biz.ConfigRevision, error) {
	return nil, nil
}

func (*putTrackingRepo) GetRevision(context.Context, string, string, string, int32) (*biz.ConfigRevision, error) {
	return nil, biz.ErrRevisionNotFound
}

func TestPutKeyRejectsMaskedSecretBeforePersistence(t *testing.T) {
	repo := &putTrackingRepo{}
	service := &ConfigService{uc: biz.NewConfigUseCase(repo, nil, nil, zap.NewNop())}

	_, err := service.PutKey(context.Background(), &v1.PutKeyRequest{
		Namespace:   "gateway",
		Environment: "pre",
		Key:         "credentials.txt",
		Format:      v1.ConfigFormat_CONFIG_FORMAT_PLAINTEXT,
		Value:       maskedValue,
		IsSecret:    true,
	})

	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, 0, repo.putCount)
}

func TestPutKeyCannotBypassMaskedPlaceholderGuardByClearingSecretFlag(t *testing.T) {
	repo := &putTrackingRepo{}
	service := &ConfigService{uc: biz.NewConfigUseCase(repo, nil, nil, zap.NewNop())}

	_, err := service.PutKey(context.Background(), &v1.PutKeyRequest{
		Namespace:   "gateway",
		Environment: "pre",
		Key:         "credentials.txt",
		Format:      v1.ConfigFormat_CONFIG_FORMAT_PLAINTEXT,
		Value:       maskedValue,
		IsSecret:    false,
	})

	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, 0, repo.putCount)
}

func TestPutKeyReturnsUnchangedResult(t *testing.T) {
	repo := &putTrackingRepo{unchanged: true}
	service := &ConfigService{uc: biz.NewConfigUseCase(repo, nil, nil, zap.NewNop())}
	resp, err := service.PutKey(context.Background(), &v1.PutKeyRequest{
		Namespace: "product", Environment: "dev", Key: "test.txt",
		Format: v1.ConfigFormat_CONFIG_FORMAT_PLAINTEXT, Value: "same",
	})
	require.NoError(t, err)
	require.True(t, resp.GetUnchanged())
}

// The data-layer regression verifies the locked-row metadata preservation. This
// test independently verifies that a real Rollback RPC uses the returned flag
// to mask the historical fixture and keeps the current description in the response.
type rollbackResponseRepo struct {
	putTrackingRepo
	input   biz.PutParams
	missing bool
}

func (r *rollbackResponseRepo) GetRevision(context.Context, string, string, string, int32) (*biz.ConfigRevision, error) {
	return &biz.ConfigRevision{EntryID: 42, Version: 1, Format: biz.FormatYAML, Value: "historical: synthetic-fixture\n", IsSecret: true}, nil
}

func (r *rollbackResponseRepo) PutEntry(_ context.Context, in biz.PutParams) (*biz.ConfigEntry, bool, error) {
	r.input = in
	if r.missing {
		return nil, false, biz.ErrKeyNotFound
	}
	return &biz.ConfigEntry{
		ID: 42, Namespace: in.Namespace, Environment: in.Environment, Key: in.Key,
		Format: in.Format, Value: in.Value, Version: 4, IsSecret: true, Description: "current description",
	}, false, nil
}

func TestRollbackResponseMasksPreservedSecret(t *testing.T) {
	repo := &rollbackResponseRepo{}
	service := &ConfigService{uc: biz.NewConfigUseCase(repo, nil, nil, zap.NewNop())}
	server := connect.NewServer()
	configv1connect.RegisterConfigServiceHandler(server, service)
	client := configv1connect.NewConfigServiceClient(connect.NewClient(connectinprocess.New(server)))
	response, err := client.Rollback(context.Background(), &v1.RollbackRequest{
		Namespace: "fixture", Environment: "dev", Key: "example.yaml", Version: 1,
	})
	require.NoError(t, err)
	require.NotNil(t, response.Entry)
	assert.True(t, response.Entry.IsSecret)
	assert.Equal(t, maskedValue, response.Entry.Value)
	assert.Equal(t, "current description", response.Entry.Description)
	assert.Equal(t, int32(4), response.Entry.Version)
	assert.True(t, repo.input.ForceRevision)
	assert.Equal(t, int64(42), repo.input.RollbackEntryID)
	assert.Equal(t, "historical: synthetic-fixture\n", repo.input.Value)
}

func TestRollbackMissingLockedEntryMapsToNotFound(t *testing.T) {
	repo := &rollbackResponseRepo{missing: true}
	service := &ConfigService{uc: biz.NewConfigUseCase(repo, nil, nil, zap.NewNop())}
	response, err := service.Rollback(context.Background(), &v1.RollbackRequest{
		Namespace: "fixture", Environment: "dev", Key: "example.yaml", Version: 1,
	})
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Nil(t, response)
}

func TestRecycleKeyRejectsUnboundIdentityBeforePersistence(t *testing.T) {
	svc := &ConfigService{uc: biz.NewConfigUseCase(&putTrackingRepo{}, nil, nil, zap.NewNop())}
	for _, req := range []*v1.RecycleKeyRequest{
		nil,
		{},
		{Namespace: "atlas", Environment: "dev", Key: "synthetic", ExpectedEntryId: 0, ExpectedVersion: 1},
		{Namespace: "atlas", Environment: "dev", Key: "synthetic", ExpectedEntryId: 1, ExpectedVersion: 0},
		{Namespace: "atlas", Environment: "dev", Key: "synthetic", ExpectedEntryId: -1, ExpectedVersion: 1},
		{Namespace: "atlas", Environment: "dev", Key: "synthetic", ExpectedEntryId: 1, ExpectedVersion: -1},
		{Namespace: "atlas", Environment: "dev", ExpectedEntryId: 1, ExpectedVersion: 1},
	} {
		_, err := svc.RecycleKey(context.Background(), req)
		require.Error(t, err)
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
}
