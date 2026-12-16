#!/bin/sh
# Translate a git describe into a package's version and release.
#
#   v1.2.3                   1.2.3 1
#   v1.2.3-rc1               1.2.3 0.rc1
#   v1.2.3-5-gabc1234-dirty  1.2.3 0.5.gabc1234.dirty
#   abc1234                  0.0.0 0.abc1234
#
# A release that starts with 0 sorts below the final one of the same version.
set -eu
describe=${1:?usage: version.sh DESCRIBE}
v=${describe#v}
tag=${v%%-*}
rest=${v#"$tag"}
case $tag in
'' | *[!0-9.]*)
	tag=0.0.0
	rest=-$v
	;;
esac
if [ -z "$rest" ]; then
	echo "$tag 1"
else
	echo "$tag 0$(echo "$rest" | tr - .)"
fi
