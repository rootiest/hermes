# The Hermes add-on (docs/haos.md): the release's static binary on Alpine, for its CA certificates. deploy.sh puts the binary beside this file.
FROM alpine:3.21
COPY hermes /usr/bin/hermes
# the add-on's config folder, so Hermes finds its files where every host keeps them (~/.config/hermes, ~/.local/share/hermes)
ENV HOME=/config
CMD ["/usr/bin/hermes", "run"]
