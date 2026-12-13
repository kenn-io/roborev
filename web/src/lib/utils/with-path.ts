const windowsRoot = /^(?:[a-zA-Z]:[\\/]|\\\\|\/\/)/;

// Whether path is root or a folder inside it. Windows paths accept either
// separator.
export function isWithin(path: string, root: string): boolean {
  const folder = (value: string) =>
    `${windowsRoot.test(value) ? value.replaceAll("\\", "/") : value}/`.replace(
      /\/+$/,
      "/",
    );
  return folder(path).startsWith(folder(root));
}

// Names the path in front of a message, unless the message already names it.
// Only a path with a separator counts, so a short entry such as `a` matching
// ordinary words still gets named.
export function withPath(path: string, message: string): string {
  const windowsPath = windowsRoot.test(path);
  const named =
    message.includes(path) ||
    (windowsPath &&
      message.replaceAll("\\", "/").includes(path.replaceAll("\\", "/")));
  return /[\\/]/.test(path) && named ? message : `${path}: ${message}`;
}
