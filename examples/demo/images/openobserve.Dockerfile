# Derived act runner image for the OpenObserve demo.
#
# See petclinic.Dockerfile for why the /var/run workaround is needed
# (Docker CopyToContainer hardening breaks act, nektos/act#6092).
FROM mcr.microsoft.com/dotnet/sdk:11.0
RUN rm -f /var/run && mkdir -p /var/run
