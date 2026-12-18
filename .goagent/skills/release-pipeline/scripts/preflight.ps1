$ErrorActionPreference = "Stop"

Write-Output "=== [1/2] Git 工作区状态 ==="
git status --short
if ($LASTEXITCODE -ne 0) {
    Write-Output "[PREFLIGHT FAIL] git status 执行失败"
    exit 1
}

Write-Output ""
Write-Output "=== [2/2] Go 静态检查 (go vet ./...) ==="
go vet ./...
if ($LASTEXITCODE -ne 0) {
    Write-Output "[PREFLIGHT FAIL] go vet 存在告警或错误"
    exit 1
}

Write-Output ""
Write-Output "[PREFLIGHT PASS] 预检门禁全部通过"
exit 0
