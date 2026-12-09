// The Help pages, made from ../docs when the UI is built (see ../help.ts).
declare module 'virtual:help' {
  export const pages: { id: string; title: string; sections: { id: string; title: string; level: number }[]; html: string }[];
}
