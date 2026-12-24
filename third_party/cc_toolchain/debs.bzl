"""Fetching and unpacking pinned .deb packages inside a repository rule.

Shared by deb_sysroot.bzl and llvm_dist.bzl. Every package is fetched by
sha256, so the result is byte-identical on every host whichever source served
it; the URL templates are only an availability chain.
"""

def _package_urls(templates, path, sha256):
    return [
        t.format(path = path, file = path.rsplit("/", 1)[-1], sha256 = sha256)
        for t in templates
    ]

def unpack_debs(rctx, packages, url_templates, output = "."):
    """Downloads every pinned .deb concurrently and unpacks its data into output.

    Args:
      rctx: the repository_ctx.
      packages: dict of pool path (pool/<component>/...) to the .deb's sha256.
      url_templates: URL templates tried in order for every package: {path} is
        the pool path, {file} its basename and {sha256} its pinned digest.
      output: directory, relative to the repository root, to unpack into.
    """
    pending = []
    for path, sha256 in packages.items():
        deb = "_debs/" + path.rsplit("/", 1)[-1]
        pending.append((deb, rctx.download(
            url = _package_urls(url_templates, path, sha256),
            output = deb,
            sha256 = sha256,
            block = False,
        )))
    for _, download in pending:
        download.wait()
    for deb, _ in pending:
        unpacked = deb + ".d"
        rctx.extract(deb, output = unpacked)
        data = [f for f in rctx.path(unpacked).readdir() if f.basename.startswith("data.tar")]
        if len(data) != 1:
            fail("%s: expected one data.tar.* member, found %s" % (deb, data))
        rctx.extract(data[0], output = output)
    rctx.delete("_debs")
