{ pkgs, lib, config, ... }:

{
  # https://devenv.sh/languages/
  languages.go = {
    enable = true;
    # gopls, delve, gotools etc. are pulled in by the module.
  };

  packages = [
    pkgs.golangci-lint
    pkgs.jujutsu
    pkgs.curl
    pkgs.jq
  ];

  env = {
    # Pure-Go build (modernc.org/sqlite): one static binary, trivial cross-compile.
    CGO_ENABLED = "0";
    GOFLAGS = "-trimpath";
  };

  # https://devenv.sh/scripts/
  scripts = {
    build.exec = ''
      mkdir -p bin
      go build -ldflags="-s -w -X olx-mcp/internal/olx.Version=$(git describe --tags --always 2>/dev/null || echo dev)" \
        -o bin/olx-mcp ./cmd/olx-mcp
    '';
    # -race needs cgo; the release build keeps CGO_ENABLED=0.
    t.exec = "CGO_ENABLED=1 go test -race ./...";
    lint.exec = "golangci-lint run ./...";
    # Live smoke test against olx.ua (a handful of polite requests). Not part of `t`.
    smoke.exec = "OLX_LIVE=1 go test -run Live -v -count=1 ./internal/olx/...";
  };

  enterShell = ''
    echo "olx-mcp dev shell — $(go version)"
    echo "scripts: build · t · lint · smoke"
  '';

  # https://devenv.sh/tests/
  enterTest = ''
    go vet ./...
    CGO_ENABLED=1 go test -race ./...
  '';

  # https://devenv.sh/git-hooks/
  git-hooks.hooks = {
    gofmt.enable = true;
    govet.enable = true;
  };
}
