#!/usr/bin/env bash
# 批量「手机号 + 短信验证码」加号 —— 直接打网关自己的面板接口，
# 加密、IAM 确认、去重合并、入池都由网关做，脚本只负责编排。
#
# 依赖：bash、curl。JSON 取值用 sed（不依赖 jq / python）。
#
# 用法：
#   export XHX_BASE=https://xhx2api.1task.cn      # 网关地址（默认就是这个）
#   export XHX_KEY=<面板 api_key>                  # 必填
#
#   1) 先用浏览器过滑块，拿到每个号一张阿里云票（captchaVerifyParam），
#      写成 **TAB 分隔** 的 phones.tsv：phone <TAB> captcha_token [<TAB> nation_code]
#      例（一行，字段之间是制表符）：
#        13800000001	{"sceneId":"1pkmy0x3","certifyId":"...","captchaVerifyParam":"..."}
#      用 TAB 不用逗号：captcha 串里本身带逗号，逗号分隔会被截断。
#
#   2) 批量发码：  ./tools/add-accounts-sms.sh send phones.tsv
#   3) 收码后登录：./tools/add-accounts-sms.sh verify codes.tsv
#      codes.tsv 每行 phone <TAB> code
#
#   交互模式（一个号一次，适合边收短信边做）：
#   ./tools/add-accounts-sms.sh once 13800000001 '<captcha_token>'
#
# 短信码 5 分钟有效、captcha 票也是一次性的，所以「发码」和「登录」必须贴近做。

set -uo pipefail

BASE="${XHX_BASE:-https://xhx2api.1task.cn}"
KEY="${XHX_KEY:-}"
STATE="${XHX_STATE:-./sms_pending.tsv}"

if [[ -z "$KEY" ]]; then
  echo "缺少 XHX_KEY（面板 api_key）" >&2
  exit 2
fi

api() { # api METHOD PATH [BODY]
  local method="$1" path="$2" body="${3:-}"
  if [[ -n "$body" ]]; then
    curl -sS -X "$method" "$BASE$path" \
      -H "Authorization: Bearer $KEY" \
      -H 'Content-Type: application/json' \
      --data "$body" --max-time 45
  else
    curl -sS -X "$method" "$BASE$path" \
      -H "Authorization: Bearer $KEY" --max-time 45
  fi
}

# 从扁平 JSON 里取字符串字段：jget '{"verification_id":"abc","via":"iam"}' verification_id
jget() {
  printf '%s' "$1" | sed -n 's/.*"'"$2"'"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
}

say() { printf '%s\n' "$*"; }
die() { printf '错误: %s\n' "$*" >&2; exit 1; }

# 发一张码，成功时把 verification_id 记进 STATE
do_send() {
  local phone="$1" captcha="$2" nation="${3:-86}"
  local body resp vid
  body=$(printf '{"phone":"%s","nation_code":"%s","captcha_param":"%s"}' \
    "$phone" "$nation" "$(json_escape "$captcha")")
  resp=$(api POST /panel/api/login/sms/send "$body")
  vid=$(jget "$resp" verification_id)
  if [[ -z "$vid" ]]; then
    say "  ✗ $phone 发码失败: $resp"
    return 1
  fi
  printf '%s\t%s\t%s\n' "$phone" "$vid" "$(date +%s)" >>"$STATE"
  say "  ✓ $phone 已发码（verification_id=$vid）"
}

# captcha_param 在后端是 Go 的 string 字段，只能传字符串：
# 阿里云回调给的是 JSON 串，直接塞进 JSON body 必须转义一次引号和反斜杠。
json_escape() {
  printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

cmd_send() {
  local csv="${1:-}"
  [[ -f "$csv" ]] || die "找不到 $csv"
  : >"$STATE"
  local ok=0 fail=0
  while IFS=$'\t' read -r phone captcha nation; do
    phone="${phone%$'\r'}"; captcha="${captcha%$'\r'}"; nation="${nation%$'\r'}"
    [[ -z "${phone// }" || "$phone" == \#* ]] && continue
    [[ -z "${captcha// }" ]] && { say "  ✗ $phone 缺 captcha_token，跳过"; fail=$((fail+1)); continue; }
    do_send "$phone" "$captcha" "${nation:-86}" && ok=$((ok+1)) || fail=$((fail+1))
    sleep 3   # 上游对发码有频率限制，别贴着打
  done <"$csv"
  say "发码完成：成功 $ok，失败 $fail。验证码 5 分钟内登录。"
}

do_verify() {
  local phone="$1" code="$2" nation="${3:-86}" vid body resp uid
  vid=$(awk -F'\t' -v p="$phone" '$1==p{print $2}' "$STATE" | tail -1)
  [[ -z "$vid" ]] && die "$phone 没有发码记录，先跑 send"
  body=$(printf '{"phone":"%s","nation_code":"%s","code":"%s","verification_id":"%s"}' \
    "$phone" "$nation" "$code" "$vid")
  resp=$(api POST /panel/api/login/sms/verify "$body")
  uid=$(printf '%s' "$resp" | sed -n 's/.*"uid"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
  if [[ -z "$uid" ]]; then
    say "  ✗ $phone 登录失败: $resp"
    return 1
  fi
  say "  ✓ $phone → uid=$uid  $resp"
}

cmd_verify() {
  local csv="${1:-}"
  [[ -f "$csv" ]] || die "找不到 $csv"
  local ok=0 fail=0
  while IFS=$'\t' read -r phone code _; do
    phone="${phone%$'\r'}"; code="${code%$'\r'}"
    [[ -z "${phone// }" || "$phone" == \#* ]] && continue
    do_verify "$phone" "$code" && ok=$((ok+1)) || fail=$((fail+1))
  done <"$csv"
  say "登录完成：成功 $ok，失败 $fail"
}

cmd_once() {
  local phone="${1:-}" captcha="${2:-}"
  [[ -n "$phone" && -n "$captcha" ]] || die "用法: once <phone> <captcha_token>"
  do_send "$phone" "$captcha" 86 || return 1
  printf '输入 %s 收到的 6 位验证码: ' "$phone"
  read -r code
  do_verify "$phone" "$code" 86
}

case "${1:-}" in
  send)   shift; cmd_send "$@" ;;
  verify) shift; cmd_verify "$@" ;;
  once)   shift; cmd_once "$@" ;;
  *)      sed -n '2,30p' "$0" ;;
esac
