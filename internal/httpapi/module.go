// Package httpapi implements the authenticated core REST API.
package httpapi

import (
	"fmt"
	"sync"
	"time"

	"filebrowser/internal/core"
)

const (
	maxLoginFailures = 8
	loginWindow      = 5 * time.Minute
	maxTextRequests  = 8
)

// Module registers the core HTTP API.
type Module struct {
	app *core.App

	uploadSlots chan struct{}

	loginMu       sync.Mutex
	loginAttempts map[string]loginAttempt
}

// New returns the core HTTP API module.
func New() core.Module { return &Module{} }

// Name implements core.Module.
func (*Module) Name() string { return "httpapi" }

// Init implements core.Module.
func (m *Module) Init(app *core.App) error {
	if app == nil || app.Public == nil || app.API == nil || app.Admin == nil {
		return fmt.Errorf("httpapi 初始化参数无效")
	}
	m.app = app
	m.uploadSlots = make(chan struct{}, 4)
	m.loginAttempts = make(map[string]loginAttempt)

	app.Public.Post("/auth/login", m.handleLogin)
	app.Public.Get("/auth/providers", m.handleProviders)
	app.Public.Get("/system/info", m.handleSystemInfo)

	app.API.Get("/auth/me", m.handleMe)
	app.API.Post("/auth/logout", m.handleLogout)
	app.API.Put("/auth/password", m.handlePassword)

	app.API.Get("/fs/mounts", m.handleMounts)
	app.API.Get("/fs/list", m.handleList)
	app.API.Get("/fs/stat", m.handleStat)
	app.API.Get("/fs/hash", m.handleHash)
	app.API.Get("/fs/tree", m.handleTree)
	app.API.Get("/fs/download", m.handleDownload)
	app.API.Get("/fs/content", m.handleReadContent)
	app.API.Put("/fs/content", m.handleWriteContent)
	app.API.Post("/fs/upload", m.handleUpload)
	app.API.Post("/fs/mkdir", m.handleMkdir)
	app.API.Post("/fs/touch", m.handleTouch)
	app.API.Post("/fs/rename", m.handleRename)
	app.API.Post("/fs/chown", m.handleChown)

	app.Admin.Get("/users", m.handleListUsers)
	app.Admin.Post("/users", m.handleCreateUser)
	app.Admin.Get("/users/{id}", m.handleGetUser)
	app.Admin.Put("/users/{id}", m.handleUpdateUser)
	app.Admin.Patch("/users/{id}", m.handleUpdateUser)
	app.Admin.Delete("/users/{id}", m.handleDeleteUser)

	app.Admin.Get("/groups", m.handleListGroups)
	app.Admin.Post("/groups", m.handleCreateGroup)
	app.Admin.Get("/groups/{id}", m.handleGetGroup)
	app.Admin.Put("/groups/{id}", m.handleUpdateGroup)
	app.Admin.Patch("/groups/{id}", m.handleUpdateGroup)
	app.Admin.Delete("/groups/{id}", m.handleDeleteGroup)

	app.Admin.Get("/storages", m.handleListStorages)
	app.Admin.Post("/storages", m.handleCreateStorage)
	app.Admin.Get("/storages/{id}", m.handleGetStorage)
	app.Admin.Put("/storages/{id}", m.handleUpdateStorage)
	app.Admin.Patch("/storages/{id}", m.handleUpdateStorage)
	app.Admin.Delete("/storages/{id}", m.handleDeleteStorage)

	app.Admin.Get("/mounts", m.handleListMounts)
	app.Admin.Post("/mounts", m.handleCreateMount)
	app.Admin.Get("/mounts/{id}", m.handleGetMount)
	app.Admin.Put("/mounts/{id}", m.handleUpdateMount)
	app.Admin.Patch("/mounts/{id}", m.handleUpdateMount)
	app.Admin.Delete("/mounts/{id}", m.handleDeleteMount)

	app.Admin.Get("/settings", m.handleListSettings)
	app.Admin.Get("/settings/{key}", m.handleGetSetting)
	app.Admin.Put("/settings", m.handlePutSetting)
	app.Admin.Post("/settings", m.handlePutSetting)
	app.Admin.Delete("/settings/{key}", m.handleDeleteSetting)

	app.SetFeature("httpapi", true)
	app.Provide("httpapi", m)
	return nil
}
