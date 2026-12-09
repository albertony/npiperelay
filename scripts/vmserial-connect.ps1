param(
    [Parameter(Mandatory)][string]$Name,
    [Parameter(Mandatory)][int]$ComPort
)
$ErrorActionPreference = 'Stop'
$pipe = (Get-VMComPort -VMName $Name -Number $ComPort).Path
if (-not $pipe) { throw "COM$ComPort of VM '$Name' has no named pipe configured" }
$pipe = $pipe -replace '\\', '/'
socat "EXEC:'npiperelay.exe -ei $pipe',pty,rawer" "STDIO,escape=0xf,rawer"
