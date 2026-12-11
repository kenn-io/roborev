// Names the path in front of a message, unless the message already names it.
export function withPath(path: string, message: string): string {
  return message.includes(path) ? message : `${path}: ${message}`;
}
