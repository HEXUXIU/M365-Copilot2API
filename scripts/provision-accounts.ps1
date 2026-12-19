param(
    [string]$CsvPath = "accounts.csv",
    [string]$Server = "http://127.0.0.1:4141",
    [string]$AdminPassword = ""
)

# login to get admin session cookie
$session = New-Object Microsoft.PowerShell.Commands.WebRequestSession
$login = Invoke-WebRequest -Uri "$Server/api/admin/login" -Method Post -Body (@{password=$AdminPassword} | ConvertTo-Json) -ContentType "application/json" -WebSession $session -UseBasicParsing
if (-not ($login.Content -match '"ok"')) { Write-Error "admin login failed"; exit 1 }

$ok = 0; $fail = 0
Import-Csv $CsvPath | ForEach-Object {
    $email = $_.email.Trim()
    $body = @{ email = $email; password = $_.password } | ConvertTo-Json
    try {
        $r = Invoke-RestMethod -Uri "$Server/api/accounts/provision" -Method Post -Body $body -ContentType "application/json" -WebSession $session
        Write-Host "[OK] $($r.account.email) status=$($r.account.status)"
        $ok++
    } catch {
        Write-Warning "${email}: $($_.ErrorDetails.Message)"
        $fail++
    }
    Start-Sleep -Milliseconds 800
}
Write-Host "`nDone: $ok ok, $fail failed"
