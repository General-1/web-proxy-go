# Builds everything and starts 3 DW nodes, the proxy and both data sources,
# each in its own window. Stop them with scripts\stop-demo.ps1.
#
#   .\scripts\start-demo.ps1                 (cache in memory)
#   .\scripts\start-demo.ps1 -Redis          (cache and client records in Redis on localhost:6379)
#   .\scripts\start-demo.ps1 -Delay 0s       (no artificial processing time)
param([switch]$Redis, [string]$Delay = "200ms")
$ErrorActionPreference = "Stop"
Set-Location (Split-Path $PSScriptRoot -Parent)

New-Item -ItemType Directory -Force bin, run | Out-Null
foreach ($c in "dw", "proxy", "source", "client") {
    go build -o "bin/$c.exe" "./cmd/$c"
    if ($LASTEXITCODE -ne 0) { exit 1 }
}
# The sources write client changes back into their file: work on copies.
Copy-Item data/source-a.json, data/source-b.xml run/ -Force

$nodes = 8081, 8082, 8083
foreach ($port in $nodes) {
    $peers = ($nodes | Where-Object { $_ -ne $port } | ForEach-Object { "http://localhost:$_" }) -join ","
    Start-Process .\bin\dw.exe -ArgumentList "-addr :$port -peers $peers -delay $Delay"
}
Start-Sleep -Seconds 1

$backends = ($nodes | ForEach-Object { "http://localhost:$_" }) -join ","
$proxyArgs = "-addr :8080 -backends $backends -ttl 10s"
if ($Redis) { $proxyArgs += " -redis localhost:6379" }
Start-Process .\bin\proxy.exe -ArgumentList $proxyArgs
Start-Sleep -Seconds 1

Start-Process .\bin\source.exe -ArgumentList "-file run/source-a.json"
Start-Process .\bin\source.exe -ArgumentList "-file run/source-b.xml"

Write-Host "Started: proxy on :8080, DW nodes on :8081-8083, sources run/source-a.json and run/source-b.xml"
Write-Host "Try:  .\bin\client.exe get -id 1 -format xml"
