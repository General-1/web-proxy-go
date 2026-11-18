# Stops every process started by start-demo.ps1.
Stop-Process -Name dw, proxy, source -ErrorAction SilentlyContinue
Write-Host "Stopped."
