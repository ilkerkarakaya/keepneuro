class Keepneuro < Formula
  desc "Local, SHA-256-verified project memory and consistency checker for AI coding agents"
  homepage "https://github.com/ilkerkarakaya/keepneuro"
  version "2.7.0"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.7.0/kn_2.7.0_darwin_arm64.tar.gz"
      sha256 "bbaa27abf7ebfc92ad89aa12e4219378bec4d00646a314dcf9ca2a361df5cebd"
    end

    on_intel do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.7.0/kn_2.7.0_darwin_amd64.tar.gz"
      sha256 "13f7f25f062a482cabd0ef65ecf8ac16230b4f6dd40c6aea201c76ad9af46183"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.7.0/kn_2.7.0_linux_arm64.tar.gz"
      sha256 "1486b24bb02e0055c0c0871848c1a472ee878d49f34754b7b7d276df3b9d2cc8"
    end

    on_intel do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.7.0/kn_2.7.0_linux_amd64.tar.gz"
      sha256 "f79c028840fd18420142b43bec2161a13baf6be294753ce5fa560bc7d7035883"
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
