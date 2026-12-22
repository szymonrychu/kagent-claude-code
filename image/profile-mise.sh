# shellcheck shell=sh
# Alpine's /etc/profile resets PATH before this runs.
case ":$PATH:" in
  *:/data/mise/shims:*) ;;
  *) PATH="$PATH:/data/mise/shims" ;;
esac
export PATH
