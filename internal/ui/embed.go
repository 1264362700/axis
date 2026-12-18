package ui

import "embed"

// Assets 包含 Web 与 Desktop 共用的全部静态前端资源。
//
//go:embed assets/*
var Assets embed.FS
