# Use only a private build context containing the reviewed static binary.
FROM scratch
COPY --chmod=0555 egress /egress
USER 65532:65532
ENTRYPOINT ["/egress"]
