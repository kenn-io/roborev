// Names the path in front of a message, unless the message already names it.
// Only a path with a separator counts, so a short entry such as `a` matching
// ordinary words still gets named.
export function withPath(path: string, message: string): string {
  return /[\\/]/.test(path) && message.includes(path)
    ? message
    : `${path}: ${message}`;
}
