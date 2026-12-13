# gh-api.sh: GitHub API calls that wait out GitHub's rate limit, sourced by
# the scripts that call the API (POSIX sh, so the sh scripts can source it
# as well as the bash ones). docs/ci.md, "GitHub's rate limit".
#
#   . .github/scripts/gh-api.sh
#   gh_api_init <who> <seconds> [<deadline> <its name>]
#   out=$(gh_api_curl <what> <curl args>...)   # the answer, or an ::error
#   out=$(gh_api_gh <what> <gh args>...)       # the same through gh
#
# gh_api_init sets the bound every call and every wait stays inside: the
# given seconds from now, or <deadline> (seconds since the epoch) when that
# is sooner; <who> starts each message. A try has GH_API_SECONDS (30) and
# a call GH_API_TRIES (4) tries, GH_API_BACKOFF (2) s times the try apart.
#
# A failure that is GitHub's rate limit (a 403 or 429 with a Retry-After
# header, X-RateLimit-Remaining 0 or "rate limit" in the answer; for gh,
# whose headers are not seen, "rate limit" or "HTTP 429" in its message,
# or "not found" or "HTTP 404" while `gh api rate_limit` gives a resource
# as spent)
# is tried up to 10 times, each after the wait GitHub asks for:
# Retry-After, else until X-RateLimit-Reset (for gh, the earliest reset of
# a resource `gh api rate_limit`, which costs none, gives as exhausted),
# else GH_API_RATE_WAIT (15) s, twice that, then four times that; plus up
# to 5 s of jitter so a run's jobs do not all come back at once. A wait
# that would end past the bound is not begun: the call fails at once,
# saying when the next try was due. A call that fails prints an ::error
# naming what it asked for and why, and returns 1: a caller never takes a
# failed call for an empty answer.
#
# Why: Landing 206's ci-green (run 49104290315) failed its 15-minute check
# on "API rate limit exceeded for installation" five times in 100 s,
# every job it checks having passed; main run 49089741994's compat parts
# failed setup on 403s four times in 12 to 15 s (#2805, #2816).

# shellcheck disable=SC2034 # the variables are the callers' too
gh_api_init() {
  GH_API_WHO=$1
  GH_API_BEGAN=$(date +%s)
  GH_API_DEADLINE=$((GH_API_BEGAN + $2))
  GH_API_BOUND="its $2 s bound"
  if [ -n "${3:-}" ] && [ "$3" -lt "$GH_API_DEADLINE" ]; then
    GH_API_DEADLINE=$3
    GH_API_BOUND="${4:-its deadline}, $((GH_API_DEADLINE - GH_API_BEGAN)) s after it started"
  fi
}

# gh_api_left: the seconds left before the bound.
gh_api_left() { echo $((GH_API_DEADLINE - $(date +%s))); }

# gh_api_why <curl status> [<stderr file>]: what a curl's exit status means,
# and its last message.
gh_api_why() {
  case $1 in
  28) _gaw="timed out" ;;
  6) _gaw="could not resolve the host" ;;
  7) _gaw="could not connect" ;;
  22) _gaw="HTTP error" ;;
  124) _gaw="timed out" ;;
  *) _gaw="exit status $1" ;;
  esac
  echo "$_gaw$(grep . "${2:-/dev/null}" 2>/dev/null | tail -n 1 | sed 's/^/ (/; s/$/)/')"
}

# gh_api_header <name> <headers file>: the last value of that header.
gh_api_header() {
  awk -F': *' -v h="$1" 'tolower($1) == h { v = $2 } END { print v }' "$2" 2>/dev/null | tr -d '\r'
}

# gh_api_jitter: 0 to 5.
gh_api_jitter() {
  _gaj=$(od -An -N2 -tu2 /dev/urandom 2>/dev/null | tr -d ' ')
  echo $((${_gaj:-0} % 6))
}

# gh_api_rate <limited> <headers file> <answer file> <stderr file> <gh>:
# when the failure was GitHub's rate limit, the seconds to wait before the
# next try, and the reason on the next line; else nothing. <limited> is the
# rate-limited tries so far, this one included; <gh> is 1 for a gh call.
gh_api_rate() {
  _gar_ra="" _gar_rem="" _gar_reset="" _gar_wait=""
  _gar_status=$(awk 'toupper($1) ~ /^HTTP\// { s = $2 } END { print s }' "$2" 2>/dev/null)
  if [ "$5" = 1 ]; then
    _gar_nf=""
    if ! grep -qiE 'rate limit|HTTP 429' "$4" "$3" 2>/dev/null; then
      # gh can say "release not found" of a release that is there when the
      # rate limit refused its lookup (main run 49109352314's build jobs,
      # spanner-emulator-1.5.58-cb.57392b206887): a "not found" is an
      # answer only while no resource is spent.
      grep -qiE 'not found|HTTP 404' "$4" 2>/dev/null || return 0
      _gar_nf=1
    fi
    # gh shows no headers: the resources rate_limit (free) says are spent.
    _gar_reset=$(gh_api_bounded 20 gh api rate_limit --jq '[.resources[] | select(.remaining == 0) | .reset] | min // empty' 2>/dev/null) || _gar_reset=""
    case $_gar_reset in
    '' | *[!0-9]*)
      _gar_reset=""
      [ -z "$_gar_nf" ] || return 0
      ;;
    *) _gar_rem=0 ;;
    esac
  else
    [ "$_gar_status" = 403 ] || [ "$_gar_status" = 429 ] || return 0
    _gar_ra=$(gh_api_header retry-after "$2")
    _gar_rem=$(gh_api_header x-ratelimit-remaining "$2")
    _gar_reset=$(gh_api_header x-ratelimit-reset "$2")
    case $_gar_ra in *[!0-9]*) _gar_ra="" ;; esac
    case $_gar_reset in *[!0-9]*) _gar_reset="" ;; esac
    if [ -z "$_gar_ra" ] && [ "$_gar_rem" != 0 ] && ! grep -qi "rate limit" "$3" 2>/dev/null; then
      return 0
    fi
  fi
  _gar_now=$(date +%s)
  if [ -n "$_gar_ra" ] && [ "$_gar_ra" -gt 0 ]; then
    _gar_wait=$_gar_ra
  elif [ "$_gar_rem" = 0 ] && [ -n "$_gar_reset" ] && [ "$_gar_reset" -gt "$_gar_now" ]; then
    _gar_wait=$((_gar_reset - _gar_now + 1))
  else
    _gar_n=$(($1 - 1))
    [ "$_gar_n" -le 2 ] || _gar_n=2
    _gar_wait=$((${GH_API_RATE_WAIT:-15} * (1 << _gar_n)))
  fi
  echo $((_gar_wait + $(gh_api_jitter)))
  echo "GitHub's rate limit (Retry-After ${_gar_ra:-none}, X-RateLimit-Remaining ${_gar_rem:-none}, X-RateLimit-Reset ${_gar_reset:-none})"
}

# gh_api_bounded <seconds> <command>...: the command, ended after that
# long where timeout(1) is there to end it (exit 124).
gh_api_bounded() {
  _gab=$1
  shift
  if command -v timeout >/dev/null 2>&1; then
    timeout -k 5 "$_gab" "$@"
  else
    "$@"
  fi
}

# gh_api_try <what> <gh> <command>...: the loop gh_api_curl and gh_api_gh
# share. The command writes the answer to $_ga_out, its stderr to $_ga_err
# and, for curl, the headers to $_ga_hdrs; $_ga_secs is its try's bound.
gh_api_try() {
  _ga_what=$1 _ga_isgh=$2
  shift 2
  _ga_tmp=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/gh-api.XXXXXX") || return 1
  _ga_out=$_ga_tmp/out _ga_err=$_ga_tmp/err _ga_hdrs=$_ga_tmp/hdrs
  _ga_try=0 _ga_max=${GH_API_TRIES:-4} _ga_limited=0 _ga_w=""
  while [ "$_ga_try" -lt "$_ga_max" ]; do
    _ga_try=$((_ga_try + 1))
    _ga_secs=$(gh_api_left)
    [ "$_ga_secs" -le "${GH_API_SECONDS:-30}" ] || _ga_secs=${GH_API_SECONDS:-30}
    if [ "$_ga_secs" -le 0 ]; then
      _ga_w="${_ga_w:+$_ga_w, then }no time was left before $GH_API_BOUND"
      break
    fi
    : >"$_ga_hdrs"
    _ga_rc=0
    "$@" >"$_ga_out" 2>"$_ga_err" || _ga_rc=$?
    if [ "$_ga_rc" = 0 ]; then
      cat "$_ga_out"
      rm -rf "$_ga_tmp"
      return 0
    fi
    _ga_w=$(gh_api_why "$_ga_rc" "$_ga_err")
    _ga_wait=$((_ga_try * ${GH_API_BACKOFF:-2}))
    _ga_rate=$(gh_api_rate $((_ga_limited + 1)) "$_ga_hdrs" "$_ga_out" "$_ga_err" "$_ga_isgh")
    if [ -n "$_ga_rate" ]; then
      _ga_limited=$((_ga_limited + 1))
      [ "$_ga_max" -ge 10 ] || _ga_max=10
      _ga_wait=$(echo "$_ga_rate" | sed -n 1p)
      _ga_w="$_ga_w, $(echo "$_ga_rate" | sed -n 2p)"
    fi
    echo "$GH_API_WHO: $_ga_what: try $_ga_try of $_ga_max failed: $_ga_w" >&2
    [ "$_ga_try" -lt "$_ga_max" ] || break
    _ga_secs=$(gh_api_left)
    if [ "$_ga_wait" -ge "$_ga_secs" ]; then
      _ga_w="$_ga_w, then no time was left before $GH_API_BOUND (the next try was due in $_ga_wait s)"
      break
    fi
    [ -z "$_ga_rate" ] || echo "$GH_API_WHO: $_ga_what: waiting $_ga_wait s for GitHub's rate limit" >&2
    sleep "$_ga_wait"
  done
  rm -rf "$_ga_tmp"
  echo "::error title=$GH_API_WHO::$_ga_what: the GitHub API call failed: $_ga_w; gave up after $_ga_try tries in $(($(date +%s) - GH_API_BEGAN)) s" >&2
  return 1
}

_gh_api_curl1() {
  curl -sS --fail-with-body --connect-timeout 10 --max-time "$_ga_secs" -D "$_ga_hdrs" -H "Authorization: Bearer $GH_TOKEN" "$@"
}

_gh_api_gh1() {
  gh_api_bounded "$_ga_secs" gh "$@"
}

# gh_api_curl <what> <curl args>...: needs GH_TOKEN.
gh_api_curl() {
  _gac_what=$1
  shift
  gh_api_try "$_gac_what" 0 _gh_api_curl1 "$@"
}

# gh_api_gh <what> <gh args>...: gh's own authentication.
gh_api_gh() {
  _gag_what=$1
  shift
  gh_api_try "$_gag_what" 1 _gh_api_gh1 "$@"
}
