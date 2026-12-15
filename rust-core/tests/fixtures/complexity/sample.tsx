// cx cyclo=3 cog=2 nest=1
export function Item(props: { on: boolean; n: number }) {
  if (props.n > 3) {
    return <b>many</b>;
  }
  return props.on ? <i>on</i> : <i>off</i>;
}
