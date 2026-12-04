# GoReleaser supplies the compiled binary for each target platform.
# The embedded BagIt validator runs a Python interpreter linked against glibc.
FROM cgr.dev/chainguard/glibc-dynamic:latest@sha256:4f076ea9e26eb05353ab8aa0af7c43f0f6086152a52dc30b212dbdd7147565c3
ARG TARGETPLATFORM
COPY --chmod=0555 ${TARGETPLATFORM}/enduro /usr/local/bin/enduro
COPY LICENSE /usr/share/licenses/enduro/LICENSE
USER 65532:65532
ENV HOME=/home/nonroot
WORKDIR /home/nonroot
EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/enduro"]
CMD ["--config", "/etc/enduro/enduro.toml"]
