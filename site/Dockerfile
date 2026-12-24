FROM ghcr.io/gohugoio/hugo:v0.173.0@sha256:2999045be0c79080ea9a748daa946ef422350040b91e5c1af5c7330763100250

USER root
RUN git config --system --add safe.directory /repo && git config --system core.quotepath false
ADD https://github.com/alex-shpak/hugo-book.git#c3319fd7fa8fa18f8f2c3dcaa4f7193652f88b15 /opt/themes/hugo-book
USER hugo:hugo
ENV HOME=/tmp HUGO_RESOURCEDIR=/tmp/hugo-resources
WORKDIR /repo/site
ENTRYPOINT ["/usr/bin/hugo"]
