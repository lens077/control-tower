package service

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	v1 "github.com/lens077/control-tower/api/config/v1"
	"github.com/lens077/control-tower/api/config/v1/configv1connect"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/iam"
	"github.com/lens077/control-tower/services/config/internal/presence"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ configv1connect.ConfigServiceHandler = (*ConfigService)(nil)

// maskedValue 密钥对外的占位值。当前值与历史版本共用同一个,
// 免得两条读路径各写各的、其中一条忘了脱敏。
const maskedValue = "******"

var errMaskedSecretPlaceholder = errors.New("masked secret placeholder cannot be saved; provide a new secret value")

type ConfigService struct {
	uc            *biz.ConfigUseCase
	machineTokens *biz.MachineTokenUseCase
	tokens        iam.TokenStore
	log           *zap.Logger
	presence      *presence.Registry
}

func NewConfigService(uc *biz.ConfigUseCase, machineTokens *biz.MachineTokenUseCase, tokens iam.TokenStore, registry *presence.Registry, logger *zap.Logger) configv1connect.ConfigServiceHandler {
	return &ConfigService{
		uc:            uc,
		machineTokens: machineTokens,
		tokens:        tokens,
		presence:      registry,
		log:           logger.Named("ConfigService"),
	}
}

func actor(ctx context.Context) string {
	if principal, ok := iam.PrincipalFromContext(ctx); ok && principal.Name != "" {
		return principal.Name
	}
	return "unknown"
}

func (s *ConfigService) toErr(err error) error {
	switch {
	case errors.Is(err, biz.ErrKeyNotFound), errors.Is(err, biz.ErrRevisionNotFound), errors.Is(err, biz.ErrRecycleNotFound):
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	case errors.Is(err, biz.ErrConfigConflict):
		return connect.NewError(connect.CodeAlreadyExists, err.Error()).WithCause(err)
	case errors.Is(err, biz.ErrInvalidFormat):
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	default:
		return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
}

func (s *ConfigService) ListNamespaces(ctx context.Context, _ *v1.ListNamespacesRequest) (*v1.ListNamespacesResponse, error) {
	infos, err := s.uc.ListNamespaces(ctx)
	if err != nil {
		return nil, s.toErr(err)
	}
	pb := make([]*v1.NamespaceInfo, 0, len(infos))
	for _, n := range infos {
		pb = append(pb, &v1.NamespaceInfo{
			Namespace:    n.Namespace,
			Environments: n.Environments,
			KeyCount:     n.KeyCount,
		})
	}
	return &v1.ListNamespacesResponse{Namespaces: pb}, nil
}

func (s *ConfigService) ListClientConnections(ctx context.Context, _ *v1.ListClientConnectionsRequest) (*v1.ListClientConnectionsResponse, error) {
	connections := s.presence.List()
	pb := make([]*v1.ClientConnection, 0, len(connections))
	for _, connection := range connections {
		targets := make([]*v1.ConfigTarget, 0, len(connection.Targets))
		for _, target := range connection.Targets {
			targets = append(targets, &v1.ConfigTarget{
				Namespace: target.Namespace, Environment: target.Environment, Key: target.Key,
			})
		}
		item := &v1.ClientConnection{
			ClientName:           connection.Name,
			ClientInstance:       connection.Instance,
			ClientVersion:        connection.Version,
			Targets:              targets,
			Watching:             connection.Watching,
			LastDisconnectReason: connection.LastDisconnectReason,
		}
		if !connection.ConnectedAt.IsZero() {
			item.ConnectedAt = timestamppb.New(connection.ConnectedAt)
		}
		if !connection.LastReadAt.IsZero() {
			item.LastReadAt = timestamppb.New(connection.LastReadAt)
		}
		if !connection.LastWatchAt.IsZero() {
			item.LastWatchAt = timestamppb.New(connection.LastWatchAt)
		}
		if !connection.DisconnectedAt.IsZero() {
			item.DisconnectedAt = timestamppb.New(connection.DisconnectedAt)
		}
		pb = append(pb, item)
	}
	response := &v1.ListClientConnectionsResponse{Connections: pb}
	// Keep the public protobuf payload stable while exposing the observation
	// scope to the Web console through a CORS-exposed response header.
	// v2:响应头经 CallInfo 写出(跨域暴露给 Web 控制台的观察范围头,契约不变)。
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set(presence.ModeHeader, string(s.presence.Mode()))
	}
	return response, nil
}

func (s *ConfigService) ListKeys(ctx context.Context, c *v1.ListKeysRequest) (*v1.ListKeysResponse, error) {
	entries, err := s.uc.ListKeys(ctx, c.Namespace, c.Environment, c.KeyPrefix)
	if err != nil {
		return nil, s.toErr(err)
	}
	pb := make([]*v1.ConfigEntry, 0, len(entries))
	for _, e := range entries {
		pb = append(pb, toPBEntry(e, true))
	}
	return &v1.ListKeysResponse{Entries: pb}, nil
}

func (s *ConfigService) GetKey(ctx context.Context, c *v1.GetKeyRequest) (*v1.GetKeyResponse, error) {
	// machine 主体的 namespace×environment 范围校验（设计：docs/design/machine-token.md）。
	if err := machineScopeGuard(ctx, c.Namespace, c.Environment); err != nil {
		return nil, err
	}
	e, err := s.uc.GetKey(ctx, c.Namespace, c.Environment, c.Key)
	if err != nil {
		return nil, s.toErr(err)
	}
	s.presence.RecordRead(clientIdentity(ctx), presence.Target{
		Namespace: c.Namespace, Environment: c.Environment, Key: c.Key,
	})
	return &v1.GetKeyResponse{Entry: toPBEntry(e, false)}, nil
}

func (s *ConfigService) PutKey(ctx context.Context, c *v1.PutKeyRequest) (*v1.PutKeyResponse, error) {
	// 读接口用该保留值脱敏；即使清掉 is_secret 也不能把它写回数据库。
	if c.Value == maskedValue {
		return nil, connect.NewError(connect.CodeInvalidArgument, errMaskedSecretPlaceholder.Error()).WithCause(errMaskedSecretPlaceholder)
	}
	// 只有 operator token 能走到这里（iam 白名单）；写范围与读范围同一条规则。
	if err := machineScopeGuard(ctx, c.Namespace, c.Environment); err != nil {
		return nil, err
	}
	e, unchanged, err := s.uc.PutKey(ctx, biz.PutParams{
		Namespace:   c.Namespace,
		Environment: c.Environment,
		Key:         c.Key,
		Format:      fromPBFormat(c.Format),
		Value:       c.Value,
		Comment:     c.Comment,
		Description: c.Description,
		IsSecret:    c.IsSecret,
		Author:      actor(ctx),
	})
	if err != nil {
		return nil, s.toErr(err)
	}
	return &v1.PutKeyResponse{Entry: toPBEntry(e, false), Unchanged: unchanged}, nil
}

func (s *ConfigService) DeleteKey(ctx context.Context, c *v1.DeleteKeyRequest) (*v1.DeleteKeyResponse, error) {
	e, err := s.uc.DeleteKey(ctx, biz.DeleteParams{Namespace: c.Namespace, Environment: c.Environment, Key: c.Key, Actor: actor(ctx), ExpectedEntryID: c.ExpectedEntryId, ExpectedVersion: c.ExpectedVersion})
	if err != nil {
		return nil, s.toErr(err)
	}
	if e == nil {
		return &v1.DeleteKeyResponse{Deleted: false}, nil
	}
	return &v1.DeleteKeyResponse{Deleted: true, Recycled: toPBDeleted(e)}, nil
}

// RecycleKey is a distinct, fail-closed capability. It can never be dispatched
// to an older server's destructive DeleteKey method. Check required binding even
// when callers bypass the HTTP validation interceptor in tests or in-process use.
func (s *ConfigService) RecycleKey(ctx context.Context, c *v1.RecycleKeyRequest) (*v1.RecycleKeyResponse, error) {
	if c == nil || c.Namespace == "" || c.Environment == "" || c.Key == "" || c.ExpectedEntryId <= 0 || c.ExpectedVersion <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "recycle requires exact key, entry ID and version")
	}
	e, err := s.uc.DeleteKey(ctx, biz.DeleteParams{Namespace: c.Namespace, Environment: c.Environment, Key: c.Key, Actor: actor(ctx), ExpectedEntryID: c.ExpectedEntryId, ExpectedVersion: c.ExpectedVersion})
	if err != nil {
		return nil, s.toErr(err)
	}
	if e == nil {
		return nil, s.toErr(biz.ErrKeyNotFound)
	}
	return &v1.RecycleKeyResponse{Recycled: toPBDeleted(e)}, nil
}

func toPBDeleted(e *biz.DeletedEntry) *v1.DeletedKey {
	return &v1.DeletedKey{DeletionId: e.DeletionID, EntryId: e.ID, Namespace: e.Namespace, Environment: e.Environment, Key: e.Key, Version: e.Version, HistoryCount: e.HistoryCount, IsSecret: e.IsSecret, Description: e.Description, DeletedBy: e.DeletedBy, DeletedAt: timestamppb.New(e.DeletedAt), ExpiresAt: timestamppb.New(e.ExpiresAt), Conflicts: e.Conflicts}
}
func (s *ConfigService) ListDeletedKeys(ctx context.Context, _ *v1.ListDeletedKeysRequest) (*v1.ListDeletedKeysResponse, error) {
	items, err := s.uc.ListDeletedKeys(ctx)
	if err != nil {
		return nil, s.toErr(err)
	}
	pb := make([]*v1.DeletedKey, 0, len(items))
	for _, item := range items {
		pb = append(pb, toPBDeleted(item))
	}
	return &v1.ListDeletedKeysResponse{Entries: pb}, nil
}
func (s *ConfigService) RestoreDeletedKey(ctx context.Context, in *v1.RestoreDeletedKeyRequest) (*v1.RestoreDeletedKeyResponse, error) {
	e, err := s.uc.RestoreDeletedKey(ctx, biz.RecycleTarget{DeletionID: in.DeletionId, Namespace: in.Namespace, Environment: in.Environment, Key: in.Key})
	if err != nil {
		return nil, s.toErr(err)
	}
	return &v1.RestoreDeletedKeyResponse{Entry: toPBEntry(e, true)}, nil
}
func (s *ConfigService) PurgeDeletedKey(ctx context.Context, in *v1.PurgeDeletedKeyRequest) (*v1.PurgeDeletedKeyResponse, error) {
	err := s.uc.PurgeDeletedKey(ctx, biz.RecycleTarget{DeletionID: in.DeletionId, Namespace: in.Namespace, Environment: in.Environment, Key: in.Key})
	if err != nil {
		return nil, s.toErr(err)
	}
	return &v1.PurgeDeletedKeyResponse{Purged: true}, nil
}

func (s *ConfigService) ListRevisions(ctx context.Context, c *v1.ListRevisionsRequest) (*v1.ListRevisionsResponse, error) {
	revs, err := s.uc.ListRevisions(ctx, c.Namespace, c.Environment, c.Key)
	if err != nil {
		return nil, s.toErr(err)
	}
	pb := make([]*v1.ConfigRevision, 0, len(revs))
	for _, r := range revs {
		pb = append(pb, toPBRevision(r))
	}
	return &v1.ListRevisionsResponse{Revisions: pb}, nil
}

func (s *ConfigService) GetRevision(ctx context.Context, c *v1.GetRevisionRequest) (*v1.GetRevisionResponse, error) {
	r, err := s.uc.GetRevision(ctx, c.Namespace, c.Environment, c.Key, c.Version)
	if err != nil {
		return nil, s.toErr(err)
	}
	return &v1.GetRevisionResponse{Revision: toPBRevision(r)}, nil
}

func (s *ConfigService) Rollback(ctx context.Context, c *v1.RollbackRequest) (*v1.RollbackResponse, error) {
	e, err := s.uc.Rollback(ctx, c.Namespace, c.Environment, c.Key, c.Version, c.Comment, actor(ctx))
	if err != nil {
		return nil, s.toErr(err)
	}
	return &v1.RollbackResponse{Entry: toPBEntry(e, false)}, nil
}

// watchHeartbeatInterval 空闲时的保活间隔。配置可能几天不变,
// 中间的负载均衡/代理会把长时间静默的连接当成死连接掐掉。
const watchHeartbeatInterval = 30 * time.Second

// WatchKeys 订阅配置变更。建流先推一遍当前值(SNAPSHOT),之后推增量。
func (s *ConfigService) WatchKeys(
	ctx context.Context,
	req *v1.WatchKeysRequest,
	stream configv1connect.ConfigServiceWatchKeysServerStream,
) error {
	ns, env, keys := req.GetNamespace(), req.GetEnvironment(), req.GetKeys()
	// machine 主体的范围校验（建流一次 + 心跳复验，见下）。
	if err := machineScopeGuard(ctx, ns, env); err != nil {
		return err
	}
	identity := clientIdentity(ctx)
	targets := watchTargets(ns, env, keys)
	disconnectReason := "client_closed"
	s.presence.StartWatch(identity, targets)
	defer func() { s.presence.StopWatch(identity, targets, disconnectReason) }()

	// 顺序很重要:先订阅再发快照。反过来的话,「读完快照」到「开始订阅」之间
	// 发生的变更会两头落空 —— 快照里是旧值,事件也没订上,客户端就此停在旧配置上。
	events, cancel := s.uc.WatchKeys(ns, env, keys)
	defer cancel()

	if err := s.sendSnapshot(ctx, stream, ns, env, keys); err != nil {
		disconnectReason = "snapshot_failed"
		return err
	}

	ticker := time.NewTicker(watchHeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// 客户端主动断开,正常收尾
			return nil

		case ev, ok := <-events:
			if !ok {
				// channel 被关闭 = 下发链路已断(见 biz.ConfigWatcher)。
				// 结束这条流让客户端重连重取快照,而不是留一条收不到事件的死流。
				disconnectReason = "config_feed_interrupted"
				return connect.NewError(connect.CodeUnavailable,
					"config change feed interrupted, reconnect to resync")
			}
			if err := s.sendEvent(ctx, stream, ev); err != nil {
				disconnectReason = "send_failed"
				return err
			}
			s.presence.TouchWatch(identity)

		case <-ticker.C:
			// 吊销断流：per-service token 在每个心跳周期复验一次。
			// 只有「确定已吊销」才断流；查询错误（如 DB 抖动）不掐流（收窄不放大）。
			if p, ok := iam.PrincipalFromContext(ctx); ok && p.Machine && p.Scope != nil {
				active, err := s.tokens.IsActive(ctx, p.Scope.TokenID)
				if err != nil {
					s.log.Warn("machine token recheck failed; keeping stream", zap.Error(err))
				} else if !active {
					disconnectReason = "token_revoked"
					return connect.NewError(connect.CodePermissionDenied,
						"machine token revoked; stream terminated")
				}
			}
			if err := stream.Send(&v1.WatchKeysResponse{
				Type: v1.WatchEventType_WATCH_EVENT_TYPE_HEARTBEAT,
			}); err != nil {
				disconnectReason = "heartbeat_failed"
				return err
			}
			s.presence.TouchWatch(identity)
		}
	}
}

// clientIdentity 从 CallInfo 读客户端自报的身份(仅用于 presence 展示)。
// v2 拿不到请求包装对象;直调(单测)无 CallInfo 时返回空身份。
func clientIdentity(ctx context.Context) presence.Identity {
	info, _ := connect.CallInfoForServerContext(ctx)
	if info == nil {
		return presence.Identity{}
	}
	return presence.Identity{
		Name:     info.RequestHeader().Get("x-config-center-client-name"),
		Instance: info.RequestHeader().Get("x-config-center-client-instance"),
		Version:  info.RequestHeader().Get("x-config-center-client-version"),
	}
}

func watchTargets(namespace, environment string, keys []string) []presence.Target {
	if len(keys) == 0 {
		return []presence.Target{{Namespace: namespace, Environment: environment, Key: "*"}}
	}
	targets := make([]presence.Target, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		targets = append(targets, presence.Target{Namespace: namespace, Environment: environment, Key: key})
	}
	return targets
}

// sendSnapshot 推送当前值。keys 为空时覆盖该 namespace+environment 下的全部 key。
func (s *ConfigService) sendSnapshot(
	ctx context.Context,
	stream configv1connect.ConfigServiceWatchKeysServerStream,
	ns, env string,
	keys []string,
) error {
	if len(keys) == 0 {
		entries, err := s.uc.ListKeys(ctx, ns, env, "")
		if err != nil {
			return s.toErr(err)
		}
		// ListKeys 只返回元数据(不含 value),这里只取 key 名,值走下面逐个回查
		keys = make([]string, 0, len(entries))
		for _, e := range entries {
			keys = append(keys, e.Key)
		}
	}

	for _, k := range keys {
		e, err := s.uc.GetKey(ctx, ns, env, k)
		if errors.Is(err, biz.ErrKeyNotFound) {
			// 点名订阅了一个还不存在的 key 不算错误:它被创建时会收到 PUT
			continue
		}
		if err != nil {
			return s.toErr(err)
		}
		if err := stream.Send(&v1.WatchKeysResponse{
			Type:  v1.WatchEventType_WATCH_EVENT_TYPE_SNAPSHOT,
			Entry: toPBEntry(e, false),
		}); err != nil {
			return err
		}
	}
	return nil
}

// sendEvent 把一条变更事件补齐成完整条目后下发。
func (s *ConfigService) sendEvent(
	ctx context.Context,
	stream configv1connect.ConfigServiceWatchKeysServerStream,
	ev biz.ChangeEvent,
) error {
	deleted := &v1.WatchKeysResponse{
		Type: v1.WatchEventType_WATCH_EVENT_TYPE_DELETE,
		Entry: &v1.ConfigEntry{
			Namespace:   ev.Namespace,
			Environment: ev.Environment,
			Key:         ev.Key,
		},
	}
	if ev.Deleted {
		return stream.Send(deleted)
	}

	// 事件只带定位信息,值在这里回查(顺带保证 is_secret 的脱敏规则与 GetKey 完全一致)
	e, err := s.uc.GetKey(ctx, ev.Namespace, ev.Environment, ev.Key)
	if errors.Is(err, biz.ErrKeyNotFound) {
		// 写入后又被立刻删掉:按删除下发,别让客户端等一个永远不来的值
		return stream.Send(deleted)
	}
	if err != nil {
		return s.toErr(err)
	}
	return stream.Send(&v1.WatchKeysResponse{
		Type:  v1.WatchEventType_WATCH_EVENT_TYPE_PUT,
		Entry: toPBEntry(e, false),
	})
}

// ---- 映射 helper ----

func toPBEntry(e *biz.ConfigEntry, metaOnly bool) *v1.ConfigEntry {
	pb := &v1.ConfigEntry{
		Id:          e.ID,
		Namespace:   e.Namespace,
		Environment: e.Environment,
		Key:         e.Key,
		Format:      toPBFormat(e.Format),
		Version:     e.Version,
		IsSecret:    e.IsSecret,
		Description: e.Description,
		UpdatedBy:   e.UpdatedBy,
		CreatedAt:   timestamppb.New(e.CreatedAt),
		UpdatedAt:   timestamppb.New(e.UpdatedAt),
	}
	// 列表仅元数据;密钥值脱敏
	if !metaOnly {
		if e.IsSecret {
			pb.Value = maskedValue
		} else {
			pb.Value = e.Value
		}
	}
	return pb
}

// toPBRevision 与 toPBEntry 用同一条脱敏规则。
// 历史版本存的是写入当时的明文,若这里不脱敏,GetKey 里被打成 ****** 的密钥
// 换成 ListRevisions/GetRevision 就能原样读出来 —— 脱敏形同虚设。
func toPBRevision(r *biz.ConfigRevision) *v1.ConfigRevision {
	value := r.Value
	if r.IsSecret {
		value = maskedValue
	}
	return &v1.ConfigRevision{
		Id:        r.ID,
		EntryId:   r.EntryID,
		Version:   r.Version,
		Format:    toPBFormat(r.Format),
		Value:     value,
		Comment:   r.Comment,
		Author:    r.Author,
		CreatedAt: timestamppb.New(r.CreatedAt),
	}
}

func toPBFormat(f biz.ConfigFormat) v1.ConfigFormat {
	switch f {
	case biz.FormatYAML:
		return v1.ConfigFormat_CONFIG_FORMAT_YAML
	case biz.FormatTOML:
		return v1.ConfigFormat_CONFIG_FORMAT_TOML
	case biz.FormatJSON:
		return v1.ConfigFormat_CONFIG_FORMAT_JSON
	case biz.FormatPlaintext:
		return v1.ConfigFormat_CONFIG_FORMAT_PLAINTEXT
	default:
		return v1.ConfigFormat_CONFIG_FORMAT_UNSPECIFIED
	}
}

func fromPBFormat(f v1.ConfigFormat) biz.ConfigFormat {
	switch f {
	case v1.ConfigFormat_CONFIG_FORMAT_YAML:
		return biz.FormatYAML
	case v1.ConfigFormat_CONFIG_FORMAT_TOML:
		return biz.FormatTOML
	case v1.ConfigFormat_CONFIG_FORMAT_JSON:
		return biz.FormatJSON
	case v1.ConfigFormat_CONFIG_FORMAT_PLAINTEXT:
		return biz.FormatPlaintext
	default:
		return biz.FormatYAML
	}
}
