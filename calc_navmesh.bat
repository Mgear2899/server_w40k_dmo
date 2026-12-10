@echo off
rem === W40K: navmesh calculation (server flag -nav) ===========================
rem Builds the server, then runs the navmesh report and writes the map.
rem Result: report in this window, visualization: ..\world\navmesh.png
rem Exit code 0 = ok, 1 = navmesh issues found.
setlocal
cd /d "%~dp0"

where go >nul 2>nul
if errorlevel 1 (
    echo [ERROR] Go toolchain not found in PATH.
    pause
    exit /b 1
)

echo Building server...
go build -o w40k-server.exe .
if errorlevel 1 (
    echo [ERROR] Build failed - see errors above.
    pause
    exit /b 1
)

rem PostgreSQL for obstacles/spawns/sites. If the DB is down the tool still
rem runs with terrain only (warning instead of spawn/site checks).
set "DATABASE_URL=postgres://w40k:w40k@localhost:5432/w40k?sslmode=disable"

w40k-server.exe -nav
set NAVRC=%errorlevel%

echo.
if "%NAVRC%"=="0" (
    echo [OK] Navmesh calculated without errors. Map: ..\world\navmesh.png
) else (
    echo [FAIL] Navmesh issues found - see [ERROR] lines above.
)
pause
exit /b %NAVRC%
