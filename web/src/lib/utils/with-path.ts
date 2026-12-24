// Names the path in front of a message, unless the message already names it.
// Only a path with a separator counts, so a short entry such as `a` matching
// ordinary words still gets named.
export function withPath(path: string, message: string): string {
  const windowsPath = /^(?:[a-zA-Z]:[\\/]|\\\\|\/\/)/.test(path);
  const named =
    message.includes(path) ||
    (windowsPath &&
      message.replaceAll("\\", "/").includes(path.replaceAll("\\", "/")));
  return /[\\/]/.test(path) && named ? message : `${path}: ${message}`;
}
