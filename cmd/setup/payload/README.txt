scripts\build-setup.ps1 copies the release's monsvc.exe here just before
building ScrewLogger-Setup.exe and removes it afterwards. Only this file is
committed; the embedded agent binary never is.
