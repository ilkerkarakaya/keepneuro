class Keepneuro < Formula
  desc "Local, SHA-256-verified project memory and consistency checker for AI coding agents"
  homepage "https://github.com/ilkerkarakaya/keepneuro"
  version "2.6.2"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.2/kn_2.6.2_darwin_arm64.tar.gz"
      sha256 "dfa4782485bb6e346fbb9e1b16ca6d6726016adb7b576cad74573dd30d3ddc8b"
    end

    on_intel do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.2/kn_2.6.2_darwin_amd64.tar.gz"
      sha256 "ebb8334605b598fb138b4f6a675c860fc20c653949bbcec56f4bd847bda3ffa2"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.2/kn_2.6.2_linux_arm64.tar.gz"
      sha256 "fb1210e07497f17ea1d04e8ffcc85e4f3b917802e7b55e2f4e9f7daee7ae96d5"
    end

    on_intel do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.2/kn_2.6.2_linux_amd64.tar.gz"
      sha256 "a49cfacc3a2d33aee4348fdffa20a2b0ed1613e0211361d0667e00086dcc9dc8"
    end
  end

  def install
    bin.install "kn"
    pkgshare.install "LICENSE", "THIRD_PARTY_NOTICES.txt", "licenses"
  end

  test do
    assert_match "kn #{version}", shell_output("#{bin}/kn version")
  end
end
