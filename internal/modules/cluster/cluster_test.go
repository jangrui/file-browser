package cluster

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"filebrowser/internal/core/coretest"
)

func TestHeartbeatPersistsNodeAndMarksStaleNodeOffline(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	stale := Node{
		ID: "stale-node", Version: "old", Status: "online",
		LastSeenAt: time.Now().UTC().Add(-2 * time.Hour), StartedAt: time.Now().UTC().Add(-3 * time.Hour),
	}
	if err := app.DB.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if err := module.heartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	var own Node
	if err := app.DB.First(&own, "id = ?", module.nodeID).Error; err != nil {
		t.Fatalf("本节点心跳未持久化：%v", err)
	}
	if own.Status != "online" || time.Since(own.LastSeenAt) > time.Minute {
		t.Fatalf("本节点心跳状态不正确：%+v", own)
	}
	if err := app.DB.First(&stale, "id = ?", stale.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stale.Status != "offline" {
		t.Fatalf("过期节点应标记离线：%+v", stale)
	}
	nodes, err := module.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("节点扩展返回数量错误：%d", len(nodes))
	}
}

func TestDatabaseLockAllowsOnlyOneHolder(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	acquired := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := module.AcquireLock(context.Background(), "cron:test", 5*time.Second, func(context.Context) error {
			close(acquired)
			<-release
			return nil
		})
		firstDone <- err
	}()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("首个数据库锁未取得")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ran, err := module.AcquireLock(ctx, "cron:test", 5*time.Second, func(context.Context) error {
		t.Fatal("竞争锁不应执行回调")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("同一数据库锁不应被第二个执行者取得")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestLimitsDisclosePrescanBoundary(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	module.limitsHTTP(recorder, nil)
	if recorder.Code != 200 {
		t.Fatalf("limits 状态码错误：%d", recorder.Code)
	}
	var limits Limits
	if err := json.Unmarshal(recorder.Body.Bytes(), &limits); err != nil {
		t.Fatal(err)
	}
	if limits.AllProtocolsPrescan {
		t.Fatal("测试基线必须明确未宣称全协议预扫描")
	}
}
