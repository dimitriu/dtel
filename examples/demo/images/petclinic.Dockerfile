# Derived act runner image for the PetClinic demo.
#
# Docker Engine >= 29.5.0 (and Debian's backported 28.5.2) hardened
# CopyToContainer: it refuses to extract into paths that traverse a
# symlink, and /var/run is a symlink to /run in most images. act copies
# workflow files into /var/run/act, so it breaks (nektos/act#6092,
# moby/moby#53258). Making /var/run a real directory works around it.
# The fix is otherwise identical to the upstream toolchain image.
FROM maven:3.10.3-eclipse-temurin-25
RUN rm -f /var/run && mkdir -p /var/run
