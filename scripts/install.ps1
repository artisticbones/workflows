param(
    [Parameter(Mandatory = $true, Position = 0)]
    [string]$TargetDir
)

$ErrorActionPreference = "Stop"

if (-not (Test-Path -Path $TargetDir -PathType Container)) {
    Write-Error "Target directory does not exist: $TargetDir"
    exit 1
}

$TargetRoot = (Resolve-Path $TargetDir).Path
$SrcRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path

Write-Host "[Install] Transplanting 5-layer test scaffold to: $TargetRoot"

$Files = @(
    "AGENTS.md",
    "Makefile",
    "test\docker-compose.test.yml",
    "test\integration\order_repo_test.go",
    "test\e2e\order_flow_test.go",
    "test\smoke\smoke_test.go",
    "test\diff\cases.json",
    "test\diff\main.go",
    "test\diff\main_test.go"
)

foreach ($rel in $Files) {
    $src = Join-Path $SrcRoot $rel
    $dst = Join-Path $TargetRoot $rel
    $parent = Split-Path $dst -Parent
    New-Item -ItemType Directory -Force -Path $parent | Out-Null
    if (-not (Test-Path $dst)) {
        Copy-Item $src $dst
        Write-Host "[Install] Created $rel"
    } else {
        Write-Host "[Install] Keep existing $rel"
    }
}

$Gitignore = Join-Path $TargetRoot ".gitignore"
if (-not (Test-Path $Gitignore)) {
    New-Item -ItemType File -Path $Gitignore | Out-Null
}
$giLines = Get-Content -Path $Gitignore -ErrorAction SilentlyContinue
foreach ($entry in @(".loop/state/", "coverage.out")) {
    if ($giLines -notcontains $entry) {
        Add-Content -Path $Gitignore -Value $entry -Encoding UTF8
    }
}

Write-Host "[Install] Done! Next inside ${TargetRoot}:"
Write-Host "  1. Run 'looper init' (to create .loop/config.yaml & .loop/SPEC.md)"
Write-Host "  2. Run 'make test-gate' to verify"
