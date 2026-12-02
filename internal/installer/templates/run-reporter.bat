@echo off
setlocal
set "DATA_DIR=__DATA_DIR__"
set "FALLBACK_BIN=__FALLBACK_BIN__"
set "AGENT_BIN=%FALLBACK_BIN%"
if exist "%DATA_DIR%\current.txt" (
    set /p "REL_DIR=" < "%DATA_DIR%\current.txt"
)
if defined REL_DIR (
    if exist "%DATA_DIR%\%REL_DIR%\ai-usage-reporter.exe" (
        set "AGENT_BIN=%DATA_DIR%\%REL_DIR%\ai-usage-reporter.exe"
    )
)
"%AGENT_BIN%" run --config "__CONFIG_PATH__" >> "__LOG_PATH__" 2>&1
endlocal
