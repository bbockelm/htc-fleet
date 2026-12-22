// leave sends the browser back to the app.
export const leave = { to: (url: string) => window.location.assign(url) };
