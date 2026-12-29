#!/bin/bash
# Install core system packages (runs as root).
set -euo pipefail
echo "- $0"

export DEBIAN_FRONTEND="${DEBIAN_FRONTEND:-noninteractive}"

echo "- apt-get update"
apt-get update -qq >/dev/null
echo "- apt-get upgrade"
apt-get upgrade -qq -y >/dev/null
echo "- apt-get install"
# Keep the list of packages sorted!
apt-get install -qq -y --no-install-recommends \
  bash-completion \
  bc \
  bind9-dnsutils \
  binutils \
  binutils-aarch64-linux-gnu \
  binutils-arm-linux-gnueabi \
  binwalk \
  bison \
  breeze-cursor-theme \
  brotli \
  bsdextrautils \
  bubblewrap \
  build-essential \
  ca-certificates \
  ccache \
  chromium \
  chromium-sandbox \
  clang \
  cmake \
  cpu-checker \
  crun \
  curl \
  dbus-x11 \
  dfu-util \
  dwarves \
  extrepo \
  ffmpeg \
  file \
  flex \
  fonts-noto-color-emoji \
  fping \
  fuse-overlayfs \
  g++-arm-linux-gnueabihf \
  gcc-arm-linux-gnueabi \
  gettext \
  git \
  gperf \
  gpg \
  gradle \
  imagemagick \
  inotify-tools \
  iproute2 \
  iputils-ping \
  jq \
  kmod \
  less \
  lib3mf-dev \
  libatomic1 \
  libboost-program-options-dev \
  libboost-regex-dev \
  libc6-dev \
  libcairo2-dev \
  libcgal-dev \
  libcurl4-openssl-dev \
  libdouble-conversion-dev \
  libeigen3-dev \
  libelf-dev \
  libffi-dev \
  libfontconfig1-dev \
  libfreetype-dev \
  libfribidi-dev \
  libgl1 \
  libgstreamer-plugins-base1.0-0 \
  libgstreamer1.0-0 \
  libguestfs-tools \
  libharfbuzz-dev \
  libjpeg-dev \
  libmpfr-dev \
  libopenblas-dev \
  libopus-dev \
  libpng-dev \
  librsvg2-bin \
  libsodium-dev \
  libssl-dev \
  libtbb-dev \
  libtiff-dev \
  libusb-1.0-0 \
  libuv1-dev \
  libvirt-clients \
  libvirt-daemon \
  libvirt-daemon-system \
  libwebkit2gtk-4.1-0 \
  libwebp-dev \
  libxml2-dev \
  libzip-dev \
  lldb \
  llvm \
  locales \
  lsof \
  man-db \
  meson \
  moreutils \
  net-tools \
  ninja-build \
  nmap \
  openjdk-21-jdk-headless \
  openssh-server \
  passt \
  pkg-config \
  podman \
  protobuf-compiler \
  python-is-python3 \
  python3 \
  qemu-kvm \
  qemu-system-arm \
  qemu-system-x86 \
  qemu-utils \
  r-base-dev \
  ripgrep \
  rsync \
  shared-mime-info \
  shellcheck \
  slirp4netns \
  sqlite3 \
  sshpass \
  strace \
  sudo \
  tcpdump \
  tcptraceroute \
  tigervnc-standalone-server \
  tigervnc-tools \
  tigervnc-viewer \
  time \
  tmux \
  tokei \
  traceroute \
  tzdata \
  uidmap \
  unzip \
  w3m \
  wget \
  whois \
  xfce4 \
  xfce4-terminal \
  xfwm4-theme-breeze \
  xvfb \
  xxd \
  zstd >/dev/null

# Debian ships llvm-lipo only under a versioned name; expose the default LLVM's copy.
ln -sf "$(llvm-config --bindir)/llvm-lipo" /usr/local/bin/llvm-lipo

# Register chromium as www-browser (the Debian virtual package for a web browser).
# Chromium Provides: www-browser but its postinst only sets up x-www-browser and gnome-www-browser.
update-alternatives --install /usr/bin/www-browser www-browser /usr/bin/chromium 40

# Configure R to use OpenBLAS via the alternatives system
ARCH=$(dpkg-architecture -qDEB_HOST_MULTIARCH)
update-alternatives --set "libblas.so.3-${ARCH}" "/usr/lib/${ARCH}/openblas-pthread/libblas.so.3"

# Remove PEP 668 marker — pip install --user is safe and this is a container.
rm -f /usr/lib/python3.*/EXTERNALLY-MANAGED

sed -i 's/^# - /- /g' /etc/extrepo/config.yaml
if ! grep -q '^en_US.UTF-8 UTF-8' /etc/locale.gen; then
  sed -i 's/^# *en_US.UTF-8 UTF-8/en_US.UTF-8 UTF-8/' /etc/locale.gen || echo 'en_US.UTF-8 UTF-8' >>/etc/locale.gen
fi
locale-gen en_US.UTF-8
update-locale LANG=en_US.UTF-8 LC_CTYPE=en_US.UTF-8
