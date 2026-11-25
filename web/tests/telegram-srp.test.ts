import test from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { telegramSRP } from "../src/api/telegram-srp.ts";

test("browser 2FA proof matches gotd/td v0.166.1 SRP.Hash for a synthetic challenge", async () => {
  const parameters = {
    p: "xxyuucaxyQSObFIvcPE/c5gNQCOOPiHBSTTQN1Y9kw9IGYoKp8FAWCKUk9IlMPTb+jNvbgrJJROVQ67UTM58NyD9UfaUWHBaxozU/mtrE6vcl0ZRKWkyhFTxj6+MWV9kJHf+lrsqlB1bzR1KyMxJiAcI+ps3jjxPOpBgvuZ8+aSkppWBEFGQfhYnU7VrD2tBDbp02KhLKhSzFE4O8ShHVP0X7ZUNWWW0ud1GWC2xF40WnGvEZbDW/5yjko/vW5rk5Bj8Feg+vqD4f6n/Xu1wBQ3tKEn0e/lZ2VaFDOkphR8NgRX2NbEF7i5OFdBLJFS/b0+t8DSxBAMRnNjjuS/MWw==",
    salt1: Buffer.from("fixture-salt-one").toString("base64"),
    salt2: Buffer.from("fixture-salt-two").toString("base64"),
    b: Buffer.alloc(256, 0x91).toString("base64"),
    g: 3,
  };
  const nonce = Uint8Array.from({length:256}, (_,i)=>(i+1)&255);
  const proof=await telegramSRP(parameters,"synthetic-2fa",nonce);
  assert.equal(createHash("sha256").update(Buffer.from(proof.a,"base64")).digest("hex"),"5c6b78ccaa1faecc9e5b33d0ac8c75debc595e74e31edf86540711d95253f738");
  assert.equal(Buffer.from(proof.m1,"base64").toString("hex"),"613e1221eacbab6c1b6d02cf817b47457241ae5d1575414f014c74cd5868e4ff");
  await assert.rejects(telegramSRP({...parameters,g:1},"synthetic-2fa"));
});
