package events

import "context"

// 跨模块扩展键；模块之间只通过 core.App.Provide / Service 与这里声明的接口交互。
const (
	ServiceQuotaRescan      = "quota.rescan"
	ServiceICAPScan         = "icap.scan"
	ServicePGPTransform     = "pgp.transform"
	ServiceWOPITokenCleanup = "wopi" + ".token_cleanup"
	ServiceClusterNodes     = "cluster.nodes"
	ServiceEventRun         = "events.run"
)

// QuotaRescanner 是 quota 模块应注册的扩展。
type QuotaRescanner interface {
	Rescan(ctx context.Context) error
}

// Scanner 是事后扫描扩展。
type Scanner interface {
	Scan(ctx context.Context, userID uint, virtualPath string) (clean bool, detail string, err error)
}

// PGPTransformer 是 PGP 加解密扩展。
type PGPTransformer interface {
	Transform(ctx context.Context, userID uint, operation, source, destination, key string) error
}

// TokenCleaner 是过期 WOPI 令牌清理扩展。
type TokenCleaner interface {
	Cleanup(ctx context.Context) (int64, error)
}

// NodeReader 是 cluster 节点列表扩展。
type NodeReader interface {
	Nodes(ctx context.Context) ([]map[string]any, error)
}

// ManualRunner 是事件模块暴露给其他模块的扩展。
type ManualRunner interface {
	Run(ctx context.Context, ruleID uint, trigger string) (uint, error)
}
