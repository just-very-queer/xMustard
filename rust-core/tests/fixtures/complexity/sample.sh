# cx cyclo=1 cog=0 nest=0
plain() {
  echo "$1"
}

# cx cyclo=4 cog=6 nest=3
nested() {
  for x in "$@"; do
    if [ "$x" -gt 0 ]; then
      while [ "$x" -gt 10 ]; do
        x=$((x - 1))
      done
    fi
  done
}

# cx cyclo=4 cog=4 nest=1
grade() {
  if [ "$1" -gt 90 ]; then
    echo a
  elif [ "$1" -gt 80 ]; then
    echo b
  elif [ "$1" -gt 70 ]; then
    echo c
  else
    echo d
  fi
}

# cx cyclo=3 cog=2 nest=0
logic() {
  [ -n "$1" ] && [ -n "$2" ] || echo none
}

# cx cyclo=3 cog=1 nest=1
kind() {
  case "$1" in
    one) echo 1 ;;
    two) echo 2 ;;
    *) echo many ;;
  esac
}

# cx cyclo=2 cog=2 nest=1
fact() {
  if [ "$1" -le 1 ]; then
    echo 1
    return
  fi
  fact $(($1 - 1))
}
