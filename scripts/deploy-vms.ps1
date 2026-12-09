# Stage A: copies the services to the EC2 instances created by Terraform and starts them.
#
#   cd infra\terraform; terraform apply      # creates the instances (cloud-init prepares them)
#   cd ..\..; .\scripts\deploy-vms.ps1       # builds, copies, restarts, smoke-tests
#
# The DW instance has no public IP, so it is reached through the gateway (SSH ProxyJump).
param(
    [string]$TerraformDir = "infra\terraform",
    [string]$User = "ubuntu"
)
$ErrorActionPreference = "Stop"
Set-Location (Split-Path $PSScriptRoot -Parent)

# Runs a native program and fails on its exit code. Windows PowerShell 5.1
# would otherwise treat any text the program writes to stderr (ssh and go
# print notices there) as a fatal error.
function Invoke-Checked([string]$what, [scriptblock]$cmd) {
    $ErrorActionPreference = "Continue"
    & $cmd 2>&1 | ForEach-Object { "$_" }
    if ($LASTEXITCODE -ne 0) { throw "$what failed (exit $LASTEXITCODE)" }
}

$gw = terraform "-chdir=$TerraformDir" output -raw gateway_public_ip
$dw = terraform "-chdir=$TerraformDir" output -raw dw_private_ip
if (-not $gw -or $gw -eq "null") { throw "No gateway IP: is enable_vms = true and was terraform apply run?" }
Write-Host "gateway: $gw   dw (private): $dw"

# 1. Linux binaries
New-Item -ItemType Directory -Force bin\linux, run | Out-Null
$env:GOOS = "linux"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
try {
    foreach ($svc in "proxy", "dw", "source") {
        Invoke-Checked "go build $svc" { go build -trimpath -ldflags "-s -w" -o "bin\linux\$svc" ".\cmd\$svc" }
    }
} finally {
    Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED
}

# 2. A private SSH config: separate known_hosts, DW reached through the gateway.
$known = (Resolve-Path run).Path + "\aws_known_hosts"
$cfg = "run\ssh_config"
@"
Host webproxy-gw
    HostName $gw
    User $User
    StrictHostKeyChecking accept-new
    UserKnownHostsFile "$known"
    LogLevel ERROR
Host webproxy-dw
    HostName $dw
    User $User
    ProxyJump webproxy-gw
    StrictHostKeyChecking accept-new
    UserKnownHostsFile "$known"
    LogLevel ERROR
"@ | Set-Content -Encoding ascii $cfg

function Invoke-Remote([string]$hostAlias, [string]$command) {
    Invoke-Checked "ssh $hostAlias" { ssh -F $cfg $hostAlias $command }
}

# 3. Wait until cloud-init has finished preparing both machines.
foreach ($h in "webproxy-gw", "webproxy-dw") {
    Write-Host "waiting for cloud-init on $h ..."
    Invoke-Remote $h "cloud-init status --wait > /dev/null; cloud-init status"
}

# 4. Gateway: the proxy.
Invoke-Checked "scp proxy" { scp -F $cfg bin\linux\proxy "webproxy-gw:/tmp/proxy" }
Invoke-Remote "webproxy-gw" "sudo install -m 0755 /tmp/proxy /opt/webproxy/proxy && sudo systemctl restart webproxy-proxy && systemctl is-active webproxy-proxy"

# 5. DW instance: three DW nodes, then the data sources (their files are copied only
#    the first time, so changes written back by the sources are kept).
Invoke-Checked "scp dw" { scp -F $cfg bin\linux\dw bin\linux\source data\source-a.json data\source-b.xml "webproxy-dw:/tmp/" }
Invoke-Remote "webproxy-dw" (@(
    "sudo install -m 0755 /tmp/dw /opt/webproxy/dw",
    "sudo install -m 0755 /tmp/source /opt/webproxy/source",
    "for f in source-a.json source-b.xml; do [ -f /var/lib/webproxy/`$f ] || sudo install -o webproxy -g webproxy -m 0644 /tmp/`$f /var/lib/webproxy/`$f; done",
    "sudo systemctl restart webproxy-dw@1 webproxy-dw@2 webproxy-dw@3",
    "sleep 2",
    "sudo systemctl restart webproxy-source@a webproxy-source@b",
    "systemctl is-active webproxy-dw@1 webproxy-dw@2 webproxy-dw@3 webproxy-source@a webproxy-source@b"
) -join " && ")

# 6. Smoke test through the public IP (nginx -> proxy -> DW).
Start-Sleep -Seconds 5
$r = Invoke-WebRequest -UseBasicParsing "http://$gw/employees/?offset=0&limit=3"
Write-Host "GET /employees/ -> $($r.StatusCode), served by $($r.Headers['X-Served-By']), cache $($r.Headers['X-Cache'])"
Write-Host $r.Content
Write-Host "`nTry: go run ./cmd/client list -target http://$gw"
