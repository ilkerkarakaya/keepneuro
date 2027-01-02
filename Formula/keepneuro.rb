class Keepneuro < Formula
  desc "Local, SHA-256-verified project memory and consistency checker for AI coding agents"
  homepage "https://github.com/ilkerkarakaya/keepneuro"
  version "2.8.0"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.8.0/kn_2.8.0_darwin_arm64.tar.gz"
      sha256 "7b674e418c22908b64c383403d0021deb2f424d0859685e6e30266c5574ae033"
    end

    on_intel do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.8.0/kn_2.8.0_darwin_amd64.tar.gz"
      sha256 "5571f2216489a9c53ce42019e3bfd7831e3b4ea02bb6b30980b513765b2dab78"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.8.0/kn_2.8.0_linux_arm64.tar.gz"
      sha256 "4db75e165adbfd07478809c2af24ea17ac2b836c9ab26bffcd9a6a80926c9f6f"
    end

    on_intel do
      url "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.8.0/kn_2.8.0_linux_amd64.tar.gz"
      sha256 "82b4ddcd8e8ff70462bc92c2c38f4f46cd077ce2f65393f7d10d80696ecd924a"
    end
  end

  def install
    bin.install "kn"
    pkgshare.install "LICENSE", "THIRD_PARTY_NOTICES.txt", "licenses"
  end

  def caveats
    <<~EOS
      After an upgrade, update the hooks and skills of your assistants once:
        kn update
    EOS
  end

  test do
    assert_match "kn #{version}", shell_output("#{bin}/kn version")
  end
end
