# One service container: a round trip that only a real Redis answers.
exec 3<>/dev/tcp/localhost/6379
printf 'SET k %s\r\nGET k\r\n' "$1" >&3
head -3 <&3
