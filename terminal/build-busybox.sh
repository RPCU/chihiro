#!/bin/sh
# Builds busybox from a list of options (first argument), in its source folder.
set -eu
make allnoconfig >/dev/null
# allnoconfig still picks ash as "sh".
sed -i '/^CONFIG_SH_IS_ASH=/d; /^CONFIG_SHELL_ASH=/d' .config
grep '^CONFIG_' "$1" | while IFS='=' read -r key value; do
	sed -i "/^# $key is not set$/d; /^$key=/d" .config
	echo "$key=$value" >>.config
done
echo '# CONFIG_SH_IS_ASH is not set' >>.config
yes '' | make oldconfig >/dev/null 2>&1 || true
make -j"$(nproc)" >build.log 2>&1 || { tail -20 build.log; exit 1; }

want='awk cut grep head less sed sort tail tr uniq wc'
make busybox.links >>build.log 2>&1
have=$(sed 's|.*/||' busybox.links | sort | xargs)
if [ "$have" != "$want" ]; then
	echo "busybox holds: $have"
	echo "expected:      $want"
	exit 1
fi
