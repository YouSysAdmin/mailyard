// Telling the answer a page is waiting for from one it no longer wants.
//
// Requests do not answer in the order they were sent. A filter changed
// twice, a message clicked while the previous one is still loading, an
// automatic refresh overtaken by a search - in each the slower answer is
// about a question nobody is asking any more, and landing last it would
// replace the right one.
//
// Call it once per thing being loaded, call the result when a request
// starts, and ask what THAT returned before writing anything down.
export function useLatest(): () => () => boolean {
  let serial = 0

  return () => {
    const mine = ++serial

    return () => mine === serial
  }
}
