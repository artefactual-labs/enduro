# GoReleaser supplies the compiled binary for each target platform.
# The embedded BagIt validator runs a Python interpreter linked against glibc.
FROM cgr.dev/chainguard/glibc-dynamic:latest@sha256:975a3e321b5169d7c78fcc559481eaacbe4220659c713ff4e896d9766f534f34
ARG TARGETPLATFORM
COPY --chmod=0555 ${TARGETPLATFORM}/enduro /usr/local/bin/enduro
COPY LICENSE /usr/share/licenses/enduro/LICENSE
USER 65532:65532
ENV HOME=/home/nonroot
WORKDIR /home/nonroot
EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/enduro"]
CMD ["--config", "/etc/enduro/enduro.toml"]
