@echo off
setlocal
set "GIT_BASH=%ProgramFiles%\Git\bin\bash.exe"
if not exist "%GIT_BASH%" set "GIT_BASH=%LocalAppData%\Programs\Git\bin\bash.exe"
if not exist "%GIT_BASH%" set "GIT_BASH=%ProgramFiles(x86)%\Git\bin\bash.exe"
if not exist "%GIT_BASH%" for %%I in (bash.exe) do set "GIT_BASH=%%~$PATH:I"
if not defined GIT_BASH (
    echo Git Bash not found. Install Git for Windows or add its bin folder to PATH. >&2
    exit /b 1
)

pushd "%~dp0" || exit /b 1
"%GIT_BASH%" --noprofile --norc build.sh
set "BUILD_EXIT=%ERRORLEVEL%"
popd
exit /b %BUILD_EXIT%
