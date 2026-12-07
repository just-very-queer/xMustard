# Every platform installs the tagged release, checked against a sha256. macOS arm64 takes
# the prebuilt release archive. The other platforms build the tagged source tarball: macOS
# Intel and Linux arm64 have no archive, and v0.1.0's Linux x86_64 archive needs glibc
# 2.39, which Ubuntu 22.04, Debian 12 and RHEL 9 lack. `make release` builds the archives
# and .github/workflows/release.yml publishes them. Its Linux leg builds on Ubuntu 22.04
# (glibc 2.35), so from its first release Linux x86_64 can take the archive (an on_intel
# block under on_linux). To move every url and sha256 to a published release, run
# `sh packaging/homebrew/bump.sh vX.Y.Z`.
class Xmustard < Formula
  desc "Governed runtime memory and grounding for coding agents (MCP server)"
  homepage "https://github.com/just-very-queer/xMustard"
  license all_of: ["MIT", "Apache-2.0"]

  stable do
    version "0.1.1"

    on_macos do
      on_arm do
        url "https://github.com/just-very-queer/xMustard/releases/download/v0.1.1/xmustard-v0.1.1-darwin-arm64.tar.gz"
        sha256 "20cc1dfaf29d9b925f0f0d306d433ef20d5161f475fcc95bc2ac952e5a322112"
      end
      on_intel do
        url "https://github.com/just-very-queer/xMustard/archive/refs/tags/v0.1.1.tar.gz"
        sha256 "f3c21a95ee719c38fc34f8abc9eb85ebcfa2851dd5f0be3bf5f0abd32910ed7d"

        depends_on "go" => :build
        depends_on "rust" => :build
      end
    end

    on_linux do
      url "https://github.com/just-very-queer/xMustard/archive/refs/tags/v0.1.1.tar.gz"
      sha256 "f3c21a95ee719c38fc34f8abc9eb85ebcfa2851dd5f0be3bf5f0abd32910ed7d"

      depends_on "go" => :build
      depends_on "rust" => :build
    end
  end

  head do
    url "https://github.com/just-very-queer/xMustard.git", branch: "main"

    depends_on "go" => :build
    depends_on "rust" => :build
  end

  def install
    # A v0.1.1 release archive holds the six binaries below, without xmustard-cursor (it
    # merged after v0.1.1; a later release archive and make release carry seven). A source
    # tree (the tagged tarball or HEAD) builds them: the Rust core does the semantic work
    # and the Go binaries shell out to it.
    unless File.exist?("rust-core/Cargo.toml")
      bin.install %w[xmustard-api xmustard-core xmustard-hook xmustard-mcp xmustard-ops xmustard-relay]
      return
    end

    # cargo install puts the crate binaries in bin: xmustard-core, xmustard-relay and
    # xmustard-cursor.
    system "cargo", "install", *std_cargo_args(path: "rust-core")
    cd "api-go" do
      %w[xmustard-api xmustard-hook xmustard-mcp xmustard-ops].each do |cmd|
        system "go", "build", *std_go_args(output: bin/cmd), "./cmd/#{cmd}"
      end
    end
  end

  def caveats
    <<~EOS
      The API and MCP server find the Rust core (xmustard-core) on PATH, which
      Homebrew puts in #{HOMEBREW_PREFIX}/bin. Override with XMUSTARD_CORE_BIN.

      Set an absolute data directory before starting the API or xmustard-ops:
        export XMUSTARD_DATA_DIR="$HOME/.local/share/xmustard"
      The default, ../backend/data, is relative to the working directory and only
      fits a source checkout's api-go directory.

      Run the API:    xmustard-api               # listens on 127.0.0.1:8042
      MCP for agents: xmustard-mcp               # stdio; set XMUSTARD_API_BASE
      Lighter stdio:  xmustard-relay             # native relay to the API's /mcp endpoint;
                                                 # set XMUSTARD_WORKSPACE_ID (HTTP has no cwd)

      The prebuilt macOS arm64 binaries are built without cgo, so the platform
      profile's PTY terminals are unavailable in them. The default core profile
      is unaffected, and source builds keep the terminals.
      See the README for MCP client registration and the nine tools.
    EOS
  end

  test do
    # xmustard-core answers a CLI subcommand without a server.
    assert_match "usage", shell_output("#{bin}/xmustard-core 2>&1", 2)

    # xmustard-mcp lists its tools over stdio JSON-RPC (no API needed for tools/list).
    out = pipe_output(
      "#{bin}/xmustard-mcp",
      %Q({"jsonrpc":"2.0","id":1,"method":"tools/list"}\n),
    )
    assert_match "\"ground\"", out
    assert_match "\"remember\"", out
  end
end
